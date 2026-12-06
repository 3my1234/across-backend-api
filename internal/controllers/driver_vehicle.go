package controllers

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Vehicle details let a customer recognise the right vehicle and know whether their
// load fits before they contact a driver. Customers only ever see approved details.
var vehicleTypes = map[string]bool{"saloon": true, "suv": true, "minivan": true, "pickup": true, "tricycle": true, "motorcycle": true}
var plateShape = regexp.MustCompile(`^[A-Z0-9][A-Z0-9 -]{2,13}[A-Z0-9]$`)
var spaces = regexp.MustCompile(`\s+`)

type vehicleDetails struct {
	VehicleType string     `json:"vehicle_type"`
	MakeModel   string     `json:"make_model"`
	Colour      string     `json:"colour"`
	PlateNumber string     `json:"plate_number"`
	Status      string     `json:"status"`
	ReviewNotes string     `json:"review_notes"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ReviewedAt  *time.Time `json:"reviewed_at"`
}

func (m *ProviderMarketplaceController) loadVehicle(ctx context.Context, provider string) (*vehicleDetails, bool, error) {
	var v vehicleDetails
	var grace bool
	err := m.db.QueryRow(ctx, `SELECT v.vehicle_type,v.make_model,v.colour,v.plate_number,v.status,v.review_notes,v.updated_at,v.reviewed_at,EXISTS(SELECT 1 FROM driver_vehicle_grace g WHERE g.provider_id=$1::uuid)
 FROM driver_vehicle_details v WHERE v.provider_id=$1::uuid`, provider).Scan(&v.VehicleType, &v.MakeModel, &v.Colour, &v.PlateNumber, &v.Status, &v.ReviewNotes, &v.UpdatedAt, &v.ReviewedAt, &grace)
	if errors.Is(err, pgx.ErrNoRows) {
		err = m.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM driver_vehicle_grace WHERE provider_id=$1::uuid)`, provider).Scan(&grace)
		return nil, grace, err
	}
	return &v, grace, err
}

// vehicleBlocksOnline says why a driver may not go online yet, or "" when they may.
func (m *ProviderMarketplaceController) vehicleBlocksOnline(ctx context.Context, provider string) (string, error) {
	v, grace, err := m.loadVehicle(ctx, provider)
	if err != nil || grace {
		return "", err
	}
	if v == nil {
		return "Add your vehicle details (type, make and model, colour and plate number) before you go online.", nil
	}
	if v.Status == "rejected" {
		return "Please correct your vehicle details before you go online.", nil
	}
	return "", nil
}

// MyVehicle: GET shows the driver's details; PUT saves them for review.
func (m *ProviderMarketplaceController) MyVehicle(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), 5*time.Second)
	defer cancel()
	c.Set("Cache-Control", "private, no-store")
	actor, _ := c.Locals("user_id").(string)
	provider, role, err := m.providerForUser(ctx, actor)
	if err != nil {
		return fiber.ErrForbidden
	}
	if c.Method() == "GET" {
		v, grace, err := m.loadVehicle(ctx, provider)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		return c.JSON(fiber.Map{"vehicle": v, "required_to_go_online": !grace})
	}
	if role != "owner" && role != "manager" {
		return fiber.ErrForbidden
	}
	var req struct {
		VehicleType string `json:"vehicle_type"`
		MakeModel   string `json:"make_model"`
		Colour      string `json:"colour"`
		PlateNumber string `json:"plate_number"`
	}
	if c.BodyParser(&req) != nil {
		return fiber.ErrBadRequest
	}
	kind := strings.ToLower(strings.TrimSpace(req.VehicleType))
	model := spaces.ReplaceAllString(strings.TrimSpace(req.MakeModel), " ")
	colour := spaces.ReplaceAllString(strings.TrimSpace(req.Colour), " ")
	plate := spaces.ReplaceAllString(strings.ToUpper(strings.TrimSpace(req.PlateNumber)), " ")
	switch {
	case !vehicleTypes[kind]:
		return fiber.NewError(422, "Choose your vehicle type")
	case len([]rune(model)) < 2 || len([]rune(model)) > 60:
		return fiber.NewError(422, "Write the make and model, for example Toyota Corolla")
	case len([]rune(colour)) < 2 || len([]rune(colour)) > 30:
		return fiber.NewError(422, "Write the colour of your vehicle")
	case !plateShape.MatchString(plate):
		return fiber.NewError(422, "Write the plate number exactly as it is on the plate, for example ABC 123 DE")
	}
	// Any change goes back to the admin; customers keep seeing nothing until it is approved.
	_, err = m.db.Exec(ctx, `INSERT INTO driver_vehicle_details(provider_id,vehicle_type,make_model,colour,plate_number) VALUES($1::uuid,$2,$3,$4,$5)
 ON CONFLICT(provider_id) DO UPDATE SET vehicle_type=EXCLUDED.vehicle_type,make_model=EXCLUDED.make_model,colour=EXCLUDED.colour,plate_number=EXCLUDED.plate_number,
 status=CASE WHEN (driver_vehicle_details.vehicle_type,driver_vehicle_details.make_model,driver_vehicle_details.colour,driver_vehicle_details.plate_number)=(EXCLUDED.vehicle_type,EXCLUDED.make_model,EXCLUDED.colour,EXCLUDED.plate_number) THEN driver_vehicle_details.status ELSE 'pending' END,
 review_notes=CASE WHEN (driver_vehicle_details.vehicle_type,driver_vehicle_details.make_model,driver_vehicle_details.colour,driver_vehicle_details.plate_number)=(EXCLUDED.vehicle_type,EXCLUDED.make_model,EXCLUDED.colour,EXCLUDED.plate_number) THEN driver_vehicle_details.review_notes ELSE '' END,
 updated_at=now()`, provider, kind, model, colour, plate)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	v, grace, err := m.loadVehicle(ctx, provider)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"vehicle": v, "required_to_go_online": !grace})
}

// AdminVehicle: GET shows a provider's details; PATCH approves or rejects them.
func (m *ProviderMarketplaceController) AdminVehicle(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.Context(), 5*time.Second)
	defer cancel()
	c.Set("Cache-Control", "private, no-store")
	provider := c.Params("provider_id")
	if _, err := uuid.Parse(provider); err != nil {
		return fiber.ErrNotFound
	}
	if c.Method() == "GET" {
		v, grace, err := m.loadVehicle(ctx, provider)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		return c.JSON(fiber.Map{"vehicle": v, "required_to_go_online": !grace})
	}
	adminID, _ := c.Locals("admin_id").(string)
	var req struct {
		Status string `json:"status"`
		Notes  string `json:"notes"`
	}
	if c.BodyParser(&req) != nil {
		return fiber.ErrBadRequest
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	notes := strings.TrimSpace(req.Notes)
	if status != "approved" && status != "rejected" {
		return fiber.NewError(422, "status must be approved or rejected")
	}
	if status == "rejected" && notes == "" {
		return fiber.NewError(422, "Write what the driver must correct")
	}
	var reviewer *string
	if _, err := uuid.Parse(adminID); err == nil {
		reviewer = &adminID
	}
	tag, err := m.db.Exec(ctx, `UPDATE driver_vehicle_details SET status=$2,review_notes=$3,reviewed_at=now(),reviewed_by=$4::uuid WHERE provider_id=$1::uuid`, provider, status, notes, reviewer)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(404, "This driver has not added vehicle details yet")
	}
	if status == "rejected" {
		// A driver who must correct details is taken offline at once, unless they were
		// approved before vehicle details existed.
		_, _ = m.db.Exec(ctx, `DELETE FROM provider_driver_presence WHERE provider_id=$1::uuid AND NOT EXISTS(SELECT 1 FROM driver_vehicle_grace WHERE provider_id=$1::uuid)`, provider)
	}
	v, grace, err := m.loadVehicle(ctx, provider)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"vehicle": v, "required_to_go_online": !grace})
}
