package controllers

import (
	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ProductTourController remembers which first-time guides each person has seen, so a
// guide is not repeated after a reinstall or on a new phone.
type ProductTourController struct{ db *pgxpool.Pool }

func NewProductTourController(db *pgxpool.Pool) *ProductTourController {
	return &ProductTourController{db: db}
}

var productTourKinds = map[string]bool{"customer": true, "provider": true, "chats": true, "townhall-customer": true, "townhall-provider": true}

// Seen lists the guides this person has already seen.
func (p *ProductTourController) Seen(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	rows, err := p.db.Query(c.Context(), `SELECT kind FROM product_tour_views WHERE user_id=$1::uuid ORDER BY kind`, userID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	seen := []string{}
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return fiber.ErrInternalServerError
		}
		seen = append(seen, kind)
	}
	if rows.Err() != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"seen": seen})
}

// MarkSeen records that this person has seen a guide. Repeating it changes nothing.
func (p *ProductTourController) MarkSeen(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	kind := c.Params("kind")
	if !productTourKinds[kind] {
		return fiber.ErrBadRequest
	}
	if _, err := p.db.Exec(c.Context(), `INSERT INTO product_tour_views(user_id,kind) VALUES($1::uuid,$2) ON CONFLICT DO NOTHING`, userID, kind); err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"seen": true})
}
