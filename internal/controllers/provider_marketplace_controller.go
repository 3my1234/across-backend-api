package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"across/backend/internal/config"
	"across/backend/internal/traffic"
	"across/backend/internal/services"
	"across/backend/internal/storage"
	"across/backend/internal/streamvideo"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const propertySafetyWarning = "Never pay a provider before you inspect and independently verify the property, its ownership, and the provider in person. Atlantic Express does not collect property or land payments."

var slugCleaner = regexp.MustCompile(`[^a-z0-9]+`)

type ProviderMarketplaceController struct {
	db              *pgxpool.Pool
	cfg             config.Config
	paymentProvider paymentProvider
	videoClient     *http.Client
	s3              *storage.S3
	stream          *streamvideo.Client
	gatewayMu       sync.Mutex
	gatewayItems    []gatewaySubscription
	gatewayExpiry   time.Time
}

func NewProviderMarketplaceController(db *pgxpool.Pool, cfg config.Config) *ProviderMarketplaceController {
	client := &http.Client{Timeout: 12 * time.Second}
	return &ProviderMarketplaceController{db: db, cfg: cfg, paymentProvider: newFlutterwaveProvider(cfg.FlutterwaveSecretKey, client), s3: storage.NewS3(cfg), stream: newStreamClient(cfg)}
}

func (m *ProviderMarketplaceController) subscriptionsRequired() bool {
	return m.cfg.ProviderSubscriptionsRequired(time.Now().UTC())
}

func (m *ProviderMarketplaceController) queueProviderActivity(ctx context.Context, providerID, listingID, eventType, title, body, dedupeKey string, metadata map[string]any) {
	encoded, _ := json.Marshal(metadata)
	_, _ = m.db.Exec(ctx, `INSERT INTO provider_marketplace_events(provider_id,listing_id,event_type,metadata)
		VALUES($1::uuid,NULLIF($2::text,'')::uuid,$3,$4::jsonb)`, providerID, listingID, eventType, encoded)
	m.queueProviderActivityEmail(ctx, providerID, title, body, dedupeKey)
}

func queueProviderActivityTx(ctx context.Context, tx pgx.Tx, providerID, listingID, eventType string, metadata map[string]any) error {
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO provider_marketplace_events(provider_id,listing_id,event_type,metadata) VALUES($1::uuid,NULLIF($2::text,'')::uuid,$3,$4::jsonb)`, providerID, listingID, eventType, encoded)
	return err
}

func (m *ProviderMarketplaceController) queueProviderActivityEmail(ctx context.Context, providerID, title, body, dedupeKey string) {
	var userID, email, name string
	if err := m.db.QueryRow(ctx, `SELECT pm.user_id::text,u.email,u.full_name
		FROM provider_members pm JOIN users u ON u.id=pm.user_id
		WHERE pm.provider_id=$1::uuid AND pm.is_active=true
		ORDER BY CASE WHEN pm.role='owner' THEN 0 ELSE 1 END,pm.created_at LIMIT 1`, providerID).Scan(&userID, &email, &name); err == nil {
		_ = services.QueueMarketplaceEmail(ctx, m.db, userID, dedupeKey, map[string]string{
			"recipient_name": name, "title": title, "body": body,
		})
	}
}

func (m *ProviderMarketplaceController) queueAdminMarketplaceEmail(ctx context.Context, title, body, dedupeKey string) {
	rows, err := m.db.Query(ctx, `SELECT email,full_name FROM admins WHERE is_active=true AND role IN ('super_admin','admin_i') ORDER BY id`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var email, name string
		if rows.Scan(&email, &name) == nil {
			_ = services.QueueDirectMarketplaceEmail(ctx, m.db, email, name, dedupeKey+":"+strings.ToLower(email), map[string]string{
				"recipient_name": name, "title": title, "body": body,
			})
		}
	}
}

type marketplaceCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

func encodeMarketplaceCursor(createdAt time.Time, id string) string {
	raw, _ := json.Marshal(marketplaceCursor{CreatedAt: createdAt, ID: id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeMarketplaceCursor(raw string) (*time.Time, any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, nil, err
	}
	var cursor marketplaceCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil || cursor.CreatedAt.IsZero() || cursor.ID == "" {
		return nil, nil, fmt.Errorf("invalid cursor")
	}
	return &cursor.CreatedAt, cursor.ID, nil
}

func marketplaceLimit(c *fiber.Ctx) int {
	limit := c.QueryInt("limit", 20)
	if limit < 1 {
		return 20
	}
	if limit > 100 {
		return 100
	}
	return limit
}

func marketplaceSlug(value string) string {
	slug := strings.Trim(slugCleaner.ReplaceAllString(strings.ToLower(strings.TrimSpace(value)), "-"), "-")
	if slug == "" {
		slug = "listing"
	}
	return slug
}

func (m *ProviderMarketplaceController) providerForUser(ctx context.Context, userID string) (string, string, error) {
	var providerID, role string
	err := m.db.QueryRow(ctx, `SELECT member.provider_id::text, member.role FROM provider_members member JOIN provider_organizations provider ON provider.id=member.provider_id WHERE member.user_id=$1::uuid AND member.is_active=true AND provider.is_active=true`, userID).Scan(&providerID, &role)
	return providerID, role, err
}

func normalizeProviderType(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "product_merchant", "service_professional", "property_host", "mobility_provider", "mixed", "other":
		return value
	default:
		return ""
	}
}

func providerTypeCapabilities(providerType string) (canSellProducts, canOfferServices bool) {
	switch providerType {
	case "product_merchant":
		return true, false
	case "service_professional", "property_host", "mobility_provider":
		return false, true
	default:
		return true, true
	}
}

func payoutCurrencyForCountry(country string) string {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "NG":
		return "NGN"
	case "GH":
		return "GHS"
	case "KE":
		return "KES"
	case "UG":
		return "UGX"
	case "TZ":
		return "TZS"
	case "ZA":
		return "ZAR"
	case "GB":
		return "GBP"
	case "US":
		return "USD"
	// Euro-area bank countries as of 2026. Other European countries must not
	// silently inherit USD; they require an explicit payout-currency decision.
	case "AT", "BE", "BG", "HR", "CY", "EE", "FI", "FR", "DE", "GR", "IE", "IT", "LV", "LT", "LU", "MT", "NL", "PT", "SK", "SI", "ES":
		return "EUR"
	default:
		return ""
	}
}

func (m *ProviderMarketplaceController) providerCapabilities(ctx context.Context, providerID string) (bool, bool, error) {
	var providerType string
	if err := m.db.QueryRow(ctx, `SELECT provider_type FROM provider_organizations WHERE id=$1::uuid AND is_active=true`, providerID).Scan(&providerType); err != nil {
		return false, false, err
	}
	products, services := providerTypeCapabilities(providerType)
	return products, services, nil
}

func (m *ProviderMarketplaceController) providerListingLimit(ctx context.Context, providerID string) (int, error) {
	var limit int
	err := m.db.QueryRow(ctx, `SELECT (provider_current_benefits($1::uuid)->>'post_limit')::int`, providerID).Scan(&limit)
	return limit, err
}

func activeProviderPlan(ctx context.Context, db *pgxpool.Pool, providerID string) (int, error) {
	var limit int
	err := db.QueryRow(ctx, `SELECT plan.listing_limit
		FROM provider_subscriptions subscription
		JOIN provider_subscription_plans plan ON plan.id=subscription.plan_id
		WHERE subscription.provider_id=$1::uuid AND subscription.status='active'
		  AND subscription.current_period_end>now()
		ORDER BY subscription.current_period_end DESC LIMIT 1`, providerID).Scan(&limit)
	return limit, err
}

func validProviderAssetURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	return strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "/api/v1/public/images/view/")
}

func (m *ProviderMarketplaceController) UpdateMyProvider(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, role, err := m.providerForUser(c.Context(), userID)
	if err != nil || (role != "owner" && role != "manager") {
		return fiber.ErrForbidden
	}
	var req struct {
		BusinessName string `json:"business_name"`
		Description  string `json:"description"`
		ContactEmail string `json:"contact_email"`
		ContactPhone string `json:"contact_phone"`
		WebsiteURL   string `json:"website_url"`
		AddressLine  string `json:"address_line"`
		City         string `json:"city"`
		State        string `json:"state"`
		CountryCode  string `json:"country_code"`
		LogoURL      string `json:"logo_url"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	if strings.TrimSpace(req.BusinessName) == "" || strings.TrimSpace(req.ContactEmail) == "" || strings.TrimSpace(req.ContactPhone) == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "business_name, contact_email, and contact_phone are required")
	}
	if req.LogoURL != "" && !validProviderAssetURL(req.LogoURL) {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "logo_url must use approved HTTPS storage")
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_organizations SET business_name=$2,description=$3,contact_email=$4,contact_phone=$5,website_url=$6,address_line=$7,city=$8,state=$9,country_code=COALESCE(NULLIF($10,''),'NG'),logo_url=$11,updated_at=now() WHERE id=$1::uuid`, providerID, strings.TrimSpace(req.BusinessName), strings.TrimSpace(req.Description), strings.TrimSpace(req.ContactEmail), strings.TrimSpace(req.ContactPhone), strings.TrimSpace(req.WebsiteURL), strings.TrimSpace(req.AddressLine), strings.TrimSpace(req.City), strings.TrimSpace(req.State), strings.ToUpper(strings.TrimSpace(req.CountryCode)), strings.TrimSpace(req.LogoURL))
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.ErrNotFound
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) PresignProviderUpload(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	var req struct {
		FileSize int64  `json:"file_size"`
		PostID   string `json:"post_id"`
		PostKind string `json:"post_kind"`
		Filename string `json:"filename"`
		MimeType string `json:"mime_type"`
		Purpose  string `json:"purpose"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	mime := strings.ToLower(strings.TrimSpace(req.MimeType))
	purpose := strings.ToLower(strings.TrimSpace(req.Purpose))
	if purpose != "listing" && purpose != "verification" && purpose != "logo" && purpose != "banner" && purpose != "post_video" {
		return fiber.NewError(fiber.StatusBadRequest, "purpose must be listing, verification, logo, or banner")
	}
	if purpose == "listing" || purpose == "post_video" {
		if e := m.checkPostUpload(c.Context(), providerID, req.PostID, req.PostKind, purpose); e != nil {
			return e
		}
	}
	allowed := supportedPortableImageMime(mime)
	if purpose == "post_video" {
		policy, e := m.postPolicy(c.Context(), providerID)
		if e != nil {
			return fiber.NewError(503, "Could not check your plan. Retry.")
		}
		if policy.Videos == 0 {
			return fiber.NewError(403, "Your business needs approval and a plan with videos before you can upload one.")
		}
		allowed = mime == "video/mp4"
	}
	if purpose == "verification" && mime == "application/pdf" {
		allowed = true
	}
	if strings.TrimSpace(req.Filename) == "" || !allowed {
		return fiber.NewError(fiber.StatusBadRequest, "only JPG, PNG, WebP, and verification PDFs are supported")
	}
	if !m.s3.Configured() {
		return fiber.NewError(fiber.StatusServiceUnavailable, "media storage is not configured")
	}
	key := storage.SafeKey("user-uploads/providers/"+providerID+"/"+purpose, req.Filename)
	if purpose == "verification" {
		key = storage.SafeKey("private/providers/"+providerID+"/verification", req.Filename)
	}
	if purpose == "post_video" {
		key = storage.SafeKey("private/video-pending/"+providerID, req.Filename)
	}
	imageProcessing := m.cfg.AsyncImageProcessing && (purpose == "listing" || purpose == "logo" || purpose == "banner")
	if imageProcessing {
		key = storage.SafeKey("private/image-pending/"+providerID, req.Filename)
	}
	var uploadURL string
	if imageProcessing {
		uploadURL, err = m.s3.PresignPutSized(key, mime, 15*time.Minute, req.FileSize)
		if err != nil {
			return fiber.NewError(422, "Supply the image file_size before uploading.")
		}
		if err = m.reserveProviderImage(c.Context(), providerID, key, purpose, mime, req.FileSize); err != nil {
			return err
		}
	} else if purpose == "post_video" {
		uploadURL, err = m.s3.PresignPutSized(key, mime, 15*time.Minute, req.FileSize)
		if err != nil {
			return fiber.NewError(422, "Supply the video file_size before uploading.")
		}
		if err = m.reserveProviderVideo(c.Context(), providerID, key, req.FileSize); err != nil {
			return err
		}
	} else {
		uploadURL, err = m.s3.PresignPut(key, mime, 15*time.Minute)
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if imageProcessing {
		return c.JSON(fiber.Map{"upload_url": uploadURL, "key": key, "expires_in": 900, "processing_required": true})
	}
	return c.JSON(fiber.Map{"upload_url": uploadURL, "view_url": m.s3.ObjectURL(key), "key": key, "expires_in": 900})
}

func (m *ProviderMarketplaceController) AddVerificationDocument(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, role, err := m.providerForUser(c.Context(), userID)
	if err != nil || (role != "owner" && role != "manager") {
		return fiber.ErrForbidden
	}
	var req struct {
		DocumentType string `json:"document_type"`
		DocumentURL  string `json:"document_url"`
		ExpiresOn    string `json:"expires_on"`
	}
	if err := c.BodyParser(&req); err != nil || strings.TrimSpace(req.DocumentType) == "" || !validProviderAssetURL(req.DocumentURL) {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "document_type and an approved document_url are required")
	}
	req.DocumentType = strings.ToLower(strings.TrimSpace(req.DocumentType))
	var expiresOn *time.Time
	if strings.TrimSpace(req.ExpiresOn) != "" {
		date, parseErr := time.Parse("2006-01-02", strings.TrimSpace(req.ExpiresOn))
		if parseErr != nil || date.Before(time.Now().UTC().Truncate(24*time.Hour)) {
			return fiber.NewError(422, "Enter the document's current expiry date as YYYY-MM-DD")
		}
		expiresOn = &date
	}
	if req.DocumentType == "ncaa_licence" && expiresOn == nil {
		return fiber.NewError(422, "Enter the expiry date on your NCAA licence")
	}
	if driverDocumentNeedsExpiry(req.DocumentType) && expiresOn == nil {
		legacy, policyErr := m.legacyDriverScreening(c.Context(), providerID)
		if policyErr != nil {
			return fiber.ErrInternalServerError
		}
		if !legacy {
			return fiber.NewError(422, "A current expiry date is required for this driver/rider document")
		}
	}
	var id string
	if driverDocument(req.DocumentType) {
		if req.DocumentURL, err = m.freezeDriverDocument(c, providerID, req.DocumentURL); err != nil {
			return err
		}
	}
	err = m.db.QueryRow(c.Context(), `INSERT INTO provider_verification_documents(provider_id,document_type,document_url,expires_on) VALUES($1::uuid,$2,$3,$4) RETURNING id::text`, providerID, strings.TrimSpace(req.DocumentType), strings.TrimSpace(req.DocumentURL), expiresOn).Scan(&id)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id, "status": "pending"})
}

func (m *ProviderMarketplaceController) ListVerificationDocuments(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	return m.listVerificationDocuments(c, providerID)
}

func (m *ProviderMarketplaceController) listVerificationDocuments(c *fiber.Ctx, providerID string) error {
	c.Set("Cache-Control", "private, no-store")
	rows, err := m.db.Query(c.Context(), `SELECT id::text,document_type,document_url,status,review_notes,created_at,reviewed_at,expires_on FROM provider_verification_documents WHERE provider_id=$1::uuid ORDER BY created_at DESC,id DESC LIMIT 100`, providerID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []fiber.Map{}
	for rows.Next() {
		var id, kind, url, status, notes string
		var created time.Time
		var reviewed *time.Time
		var expires *time.Time
		if err := rows.Scan(&id, &kind, &url, &status, &notes, &created, &reviewed, &expires); err != nil {
			return fiber.ErrInternalServerError
		}
		if m.s3 != nil && m.s3.Configured() {
			key := m.s3.KeyFromURL(url)
			if strings.Contains(key, "/verification/") {
				if signed, e := m.s3.ObjectGetURL(key, 5*time.Minute); e == nil {
					url = signed
				} else {
					url = ""
				}
			}
		}
		var expiry string
		if expires != nil {
			expiry = expires.Format("2006-01-02")
		}
		items = append(items, fiber.Map{"id": id, "document_type": kind, "document_url": url, "status": status, "review_notes": notes, "created_at": created, "reviewed_at": reviewed, "expires_on": expiry})
	}
	if rows.Err() != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	var driverName string
	var isDriver, isFlightSeller bool
	if err := m.db.QueryRow(c.Context(), `SELECT u.full_name,COALESCE((to_jsonb(p)->>'is_flight_seller')::boolean,false),p.is_driver OR EXISTS(SELECT 1 FROM provider_listings l WHERE l.provider_id=p.id AND (l.category||' '||l.title) ~* '(^|[^a-z])(drivers?|chauffeurs?|taxi|riders?|couriers?|dispatch)([^a-z]|$)') FROM provider_organizations p JOIN users u ON u.id=p.owner_user_id WHERE p.id=$1::uuid`, providerID).Scan(&driverName, &isFlightSeller, &isDriver); err != nil {
		return fiber.ErrInternalServerError
	}
	required, optional := []string{"government_id"}, []string{}
	if isFlightSeller {
		required, optional = []string{"government_id", "cac_certificate", "ncaa_licence", "iata_certificate"}, []string{"nanta_certificate"}
	}
	if isDriver {
		if err := m.db.QueryRow(c.Context(), `SELECT array_agg(document_type) FROM driver_required_documents($1::uuid)`, providerID).Scan(&required); err != nil {
			return fiber.ErrInternalServerError
		}
	}
	return c.JSON(fiber.Map{"items": items, "driver_name": driverName, "is_driver": isDriver, "is_flight_seller": isFlightSeller, "required_documents": required, "optional_documents": optional, "driver_licence_counts_as_id": true, "legacy_driver_screening": isDriver && len(required) == 3})
}

func (m *ProviderMarketplaceController) AdminListVerificationDocuments(c *fiber.Ctx) error {
	return m.listVerificationDocuments(c, c.Params("provider_id"))
}

func (m *ProviderMarketplaceController) AdminReviewVerificationDocument(c *fiber.Ctx) error {
	adminID, _ := c.Locals("admin_id").(string)
	var req struct {
		Status            string `json:"status"`
		Notes             string `json:"notes"`
		EvidenceConfirmed bool   `json:"evidence_confirmed"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "approved" && status != "rejected" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "status must be approved or rejected")
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_verification_documents SET status=$3,review_notes=$4,reviewed_at=now(),reviewed_by=$5::uuid WHERE id=$1::uuid AND provider_id=$2::uuid AND ($3<>'approved' OR (((SELECT count(*)=3 FROM driver_required_documents(provider_id)) OR ((expires_on IS NULL OR expires_on>=CURRENT_DATE) AND (document_type NOT IN ('drivers_license','vehicle_insurance','roadworthiness','ncaa_licence') OR expires_on IS NOT NULL))) AND (document_type NOT IN ('drivers_license','driver_face','driver_vehicle','driver_plate','vehicle_registration','vehicle_insurance','roadworthiness','driver_lasrra','driver_lasdri') OR $6)))`, c.Params("document_id"), c.Params("provider_id"), status, strings.TrimSpace(req.Notes), adminID, req.EvidenceConfirmed)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if m.db.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM provider_verification_documents WHERE id=$1::uuid AND provider_id=$2::uuid)`, c.Params("document_id"), c.Params("provider_id")).Scan(&exists) == nil && exists {
			return fiber.NewError(422, "Confirm the original driver evidence and matching current expiry date before approval. Reject incorrect details for resubmission.")
		}
		return fiber.ErrNotFound
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) Onboard(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	if _, err := uuid.Parse(userID); err != nil {
		return fiber.NewError(fiber.StatusUnauthorized, "sign in again to create a provider profile")
	}
	var req struct {
		BusinessName      string `json:"business_name"`
		ProviderType      string `json:"provider_type"`
		ProviderTypeOther string `json:"provider_type_other"`
		Description       string `json:"description"`
		ContactEmail      string `json:"contact_email"`
		ContactPhone      string `json:"contact_phone"`
		WebsiteURL        string `json:"website_url"`
		AddressLine       string `json:"address_line"`
		City              string `json:"city"`
		State             string `json:"state"`
		CountryCode       string `json:"country_code"`
		LogoURL           string `json:"logo_url"`
		IsDriver          bool   `json:"is_driver"`
		IsFlightSeller    bool   `json:"is_flight_seller"`
		TransportRole     string `json:"transport_role"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid provider profile")
	}
	if strings.TrimSpace(req.BusinessName) == "" || strings.TrimSpace(req.ContactEmail) == "" || strings.TrimSpace(req.ContactPhone) == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "business_name, contact_email, and contact_phone are required")
	}
	providerType := normalizeProviderType(req.ProviderType)
	if providerType == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "choose the provider type that best describes your work")
	}
	if providerType == "other" && strings.TrimSpace(req.ProviderTypeOther) == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "describe the products or services you intend to offer")
	}
	baseSlug := marketplaceSlug(req.BusinessName)
	providerID := uuid.New()
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	_, err = tx.Exec(c.Context(), `
		INSERT INTO provider_organizations(
			id, owner_user_id, business_name, provider_type, provider_type_other, slug, description, contact_email,
			contact_phone, website_url, address_line, city, state, country_code, logo_url
		)
		VALUES(
			$1::uuid, $2::uuid, $3::text, $4::text, $5::text, $6::text || '-' || left($1::text, 8),
			$7::text, $8::text, $9::text, $10::text, $11::text, $12::text,
			$13::text, COALESCE(NULLIF($14::text, ''), 'NG'), $15::text
		)
	`, providerID, userID, strings.TrimSpace(req.BusinessName), providerType, strings.TrimSpace(req.ProviderTypeOther), baseSlug, strings.TrimSpace(req.Description), strings.TrimSpace(req.ContactEmail), strings.TrimSpace(req.ContactPhone), strings.TrimSpace(req.WebsiteURL), strings.TrimSpace(req.AddressLine), strings.TrimSpace(req.City), strings.TrimSpace(req.State), strings.ToUpper(strings.TrimSpace(req.CountryCode)), strings.TrimSpace(req.LogoURL))
	if err != nil {
		log.Printf("provider onboarding organization insert failed user_id=%s provider_id=%s: %v", userID, providerID, err)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fiber.NewError(fiber.StatusConflict, "provider profile already exists")
		}
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return fiber.NewError(fiber.StatusUnauthorized, "your account session is no longer valid; sign in again")
		}
		return fiber.NewError(fiber.StatusInternalServerError, "could not create provider profile")
	}
	if req.IsFlightSeller && !m.cfg.FlightsOpen {
		return fiber.NewError(422, FlightsComingSoon+" Please turn off flight tickets to continue.")
	}
	if req.IsDriver && req.IsFlightSeller {
		return fiber.NewError(422, "Choose either driver or rider, or flight tickets. Register a separate business for the other.")
	}
	if req.IsFlightSeller {
		if _, err = tx.Exec(c.Context(), `UPDATE provider_organizations SET is_flight_seller=true WHERE id=$1::uuid`, providerID); err != nil {
			return fiber.NewError(500, "Could not save flight seller verification requirements.")
		}
	}
	if req.TransportRole != "" && (!req.IsDriver || req.TransportRole != "driver" && req.TransportRole != "rider") {
		return fiber.NewError(422, "Choose car driver or rider.")
	}
	if req.IsDriver {
		if _, err = tx.Exec(c.Context(), `UPDATE provider_organizations SET is_driver=true,transport_role=$2 WHERE id=$1::uuid`, providerID, req.TransportRole); err != nil {
			return fiber.NewError(500, "Could not save driver verification requirements.")
		}
	}
	if _, err = tx.Exec(c.Context(), `INSERT INTO provider_members(provider_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, providerID, userID); err != nil {
		log.Printf("provider onboarding membership insert failed user_id=%s provider_id=%s: %v", userID, providerID, err)
		return fiber.NewError(fiber.StatusInternalServerError, "could not assign provider account owner")
	}
	if _, err = tx.Exec(c.Context(), `INSERT INTO provider_marketplace_events(provider_id,actor_user_id,event_type) VALUES($1::uuid,$2::uuid,'provider_onboarded')`, providerID, userID); err != nil {
		log.Printf("provider onboarding audit insert failed user_id=%s provider_id=%s: %v", userID, providerID, err)
		return fiber.NewError(fiber.StatusInternalServerError, "could not record provider onboarding")
	}
	if err = tx.Commit(c.Context()); err != nil {
		log.Printf("provider onboarding commit failed user_id=%s provider_id=%s: %v", userID, providerID, err)
		return fiber.NewError(fiber.StatusInternalServerError, "could not finish provider onboarding")
	}
	products, services := providerTypeCapabilities(providerType)
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": providerID, "provider_type": providerType, "can_sell_products": products, "can_offer_services": services, "verification_status": "pending"})
}

func (m *ProviderMarketplaceController) ListPayoutBanks(c *fiber.Ctx) error {
	country := strings.ToUpper(strings.TrimSpace(c.Query("country", "NG")))
	if len(country) != 2 {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "use a two-letter bank country code")
	}
	banks, err := m.paymentProvider.ListBanks(c.Context(), country)
	if err != nil {
		var providerErr *paymentProviderError
		if errors.As(err, &providerErr) {
			return fiber.NewError(fiber.StatusBadGateway, providerErr.Message)
		}
		return fiber.NewError(fiber.StatusBadGateway, "bank list is temporarily unavailable")
	}
	return c.JSON(fiber.Map{"country_code": country, "items": banks})
}

func (m *ProviderMarketplaceController) ConfigurePayoutAccount(c *fiber.Ctx) error {
	return fiber.NewError(410, "Product payments are arranged directly with sellers. Settlement-account setup has been retired; Flutterwave is used for provider subscriptions.")
}

func (m *ProviderMarketplaceController) legacyConfigurePayoutAccount(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, role, err := m.providerForUser(c.Context(), userID)
	if err != nil || role != "owner" {
		return fiber.ErrForbidden
	}
	products, _, err := m.providerCapabilities(c.Context(), providerID)
	if err != nil || !products {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "settlement accounts are only required for providers that sell products")
	}
	var req struct {
		CountryCode   string `json:"country_code"`
		AccountBank   string `json:"account_bank"`
		AccountNumber string `json:"account_number"`
		SwiftCode     string `json:"swift_code"`
		RoutingNumber string `json:"routing_number"`
		BankBranch    string `json:"bank_branch"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid settlement account")
	}
	country := strings.ToUpper(strings.TrimSpace(req.CountryCode))
	bank := strings.TrimSpace(req.AccountBank)
	account := strings.ReplaceAll(strings.TrimSpace(req.AccountNumber), " ", "")
	if len(country) != 2 || bank == "" || len(account) < 4 || len(account) > 34 {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "country, bank, and a valid account number are required")
	}
	payoutCurrency := payoutCurrencyForCountry(country)
	if payoutCurrency == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "seller settlement is not yet supported for this bank country")
	}
	// Serialize external account creation across API instances. Never retry an
	// ambiguous gateway mutation automatically or attach another seller's account.
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	var locked bool
	if err := tx.QueryRow(c.Context(), `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, "provider-payout:"+providerID).Scan(&locked); err != nil {
		return fiber.ErrInternalServerError
	}
	if !locked {
		return fiber.NewError(fiber.StatusConflict, "your bank account is already being connected; wait a moment and refresh before trying again")
	}
	var existingStatus string
	if err := tx.QueryRow(c.Context(), `SELECT status FROM provider_payout_accounts WHERE provider_id=$1::uuid`, providerID).Scan(&existingStatus); err == nil {
		return fiber.NewError(fiber.StatusConflict, "Your payout account is already connected. To change it, contact support@atlxpres.com.")
	} else if err != pgx.ErrNoRows {
		return fiber.ErrInternalServerError
	}
	var business, phone, email string
	if err := tx.QueryRow(c.Context(), `SELECT business_name,contact_phone,contact_email FROM provider_organizations WHERE id=$1::uuid`, providerID).Scan(&business, &phone, &email); err != nil {
		return fiber.ErrInternalServerError
	}
	result, err := m.paymentProvider.CreateCollectionSubaccount(c.Context(), collectionSubaccountInput{
		AccountBank: bank, AccountNumber: account, BusinessName: business,
		BusinessMobile: phone, BusinessEmail: email, Country: country,
		SwiftCode: req.SwiftCode, RoutingNumber: req.RoutingNumber, BankBranch: req.BankBranch,
	})
	if err != nil {
		var providerErr *paymentProviderError
		if errors.As(err, &providerErr) {
			if strings.Contains(strings.ToLower(providerErr.Message), "subaccount") && strings.Contains(strings.ToLower(providerErr.Message), "already exists") {
				return fiber.NewError(fiber.StatusConflict, "This bank account is already connected to Flutterwave. Use a different bank account, or contact support@atlxpres.com for help with its existing connection.")
			}
			return fiber.NewError(fiber.StatusBadGateway, providerErr.Message)
		}
		return fiber.NewError(fiber.StatusBadGateway, "could not connect the Flutterwave settlement account")
	}
	last4 := account
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	_, err = tx.Exec(c.Context(), `
		INSERT INTO provider_payout_accounts(
			provider_id,country_code,currency_code,account_bank,account_number_last4,
			account_name,bank_name,flutterwave_subaccount_id,flutterwave_subaccount_numeric_id,status
		) VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,'active')
	`, providerID, country, payoutCurrency, bank, last4,
		strings.TrimSpace(result.AccountName), strings.TrimSpace(result.BankName),
		result.SubaccountID, result.NumericID)
	if err == nil {
		err = tx.Commit(c.Context())
	}
	if err != nil {
		log.Printf("Flutterwave subaccount created but local settlement save failed provider_id=%s subaccount_id=%s: %v", providerID, result.SubaccountID, err)
		return fiber.NewError(fiber.StatusInternalServerError, "Flutterwave connected the account, but Atlantic Express could not finish saving it; contact support before retrying")
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{
		"status": "active", "provider": "flutterwave", "bank_name": result.BankName,
		"account_name": result.AccountName, "account_number_masked": "****" + last4,
		"service_fee_percent": marketplaceServiceFeeRate * 100,
	})
}

func (m *ProviderMarketplaceController) MyProvider(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	var id, business, providerType, providerTypeOther, slug, description, email, phone, website, logo, address, city, state, country, verification, notes string
	var active, isDriver, isFlightSeller bool
	var created time.Time
	var subStatus, subBillingMode, subBillingProvider string
	var periodEnd *time.Time
	err := m.db.QueryRow(c.Context(), `SELECT p.id::text,p.business_name,p.provider_type,p.provider_type_other,p.slug,p.description,p.contact_email,p.contact_phone,p.website_url,p.logo_url,p.address_line,p.city,p.state,p.country_code,p.verification_status,p.verification_notes,p.is_active,p.created_at,COALESCE(s.status,'none'),s.current_period_end,COALESCE(s.billing_mode,'recurring'),COALESCE(s.billing_provider,'flutterwave'),COALESCE((to_jsonb(p)->>'is_driver')::boolean,false),COALESCE((to_jsonb(p)->>'is_flight_seller')::boolean,false) FROM provider_organizations p JOIN provider_members pm ON pm.provider_id=p.id AND pm.user_id=$1::uuid AND pm.is_active=true LEFT JOIN LATERAL (SELECT status,current_period_end,COALESCE(to_jsonb(provider_subscriptions)->>'billing_mode','recurring') AS billing_mode,COALESCE(to_jsonb(provider_subscriptions)->>'billing_provider','flutterwave') AS billing_provider FROM provider_subscriptions WHERE provider_id=p.id ORDER BY (status='active' AND current_period_end>now()) DESC,COALESCE(to_jsonb(provider_subscriptions)->>'billing_provider','')='free_month',current_period_end DESC NULLS LAST,created_at DESC LIMIT 1) s ON true`, userID).Scan(&id, &business, &providerType, &providerTypeOther, &slug, &description, &email, &phone, &website, &logo, &address, &city, &state, &country, &verification, &notes, &active, &created, &subStatus, &periodEnd, &subBillingMode, &subBillingProvider, &isDriver, &isFlightSeller)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusNotFound, "provider profile not found")
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	products, services := providerTypeCapabilities(providerType)
	payout := fiber.Map{"status": "not_configured", "provider": "flutterwave", "service_fee_percent": marketplaceServiceFeeRate * 100}
	if products {
		var payoutStatus, payoutCountry, payoutCurrency, payoutBank, payoutLast4, payoutName string
		payoutErr := m.db.QueryRow(c.Context(), `SELECT status,country_code,currency_code,bank_name,account_number_last4,account_name FROM provider_payout_accounts WHERE provider_id=$1::uuid`, id).Scan(&payoutStatus, &payoutCountry, &payoutCurrency, &payoutBank, &payoutLast4, &payoutName)
		if payoutErr == nil {
			payout = fiber.Map{"status": payoutStatus, "provider": "flutterwave", "country_code": payoutCountry, "currency_code": payoutCurrency, "bank_name": payoutBank, "account_number_masked": "****" + payoutLast4, "account_name": payoutName, "service_fee_percent": marketplaceServiceFeeRate * 100}
		} else if payoutErr != pgx.ErrNoRows {
			return fiber.ErrInternalServerError
		}
	}
	required := m.subscriptionsRequired()
	if until := launchAccess(traffic.Now().Launch, active && verification == "approved", subStatus, periodEnd, time.Now()); until != nil {
		subStatus, subBillingMode, subBillingProvider, periodEnd = "active", "one_time", "free_launch", until
	}
	var transportRole string
	if err := m.db.QueryRow(c.Context(), `SELECT COALESCE(to_jsonb(p)->>'transport_role','') FROM provider_organizations p WHERE id=$1::uuid`, id).Scan(&transportRole); err != nil {
		return fiber.ErrInternalServerError
	}
	return providerIdentityJSON(c, m.db, fiber.Map{"transport_role": transportRole, "id": id, "business_name": business, "is_driver": isDriver, "is_flight_seller": isFlightSeller, "provider_type": providerType, "provider_type_other": providerTypeOther, "can_sell_products": products, "can_offer_services": services, "slug": slug, "description": description, "contact_email": email, "contact_phone": phone, "website_url": website, "logo_url": logo, "address_line": address, "city": city, "state": state, "country_code": country, "verification_status": verification, "verification_notes": notes, "is_active": active, "created_at": created, "subscription": fiber.Map{"status": subStatus, "billing_mode": subBillingMode, "billing_provider": subBillingProvider, "current_period_end": periodEnd, "required": required, "launch_access_active": traffic.Now().Launch.Active, "launch_ends_at": traffic.Now().Launch.EndsAt, "free_plan": true}, "payout_account": payout}, m.s3)
}

type listingPayload struct {
	ListingType     string         `json:"listing_type"`
	Title           string         `json:"title"`
	Description     string         `json:"description"`
	Category        string         `json:"category"`
	ContactEmail    string         `json:"contact_email"`
	ContactPhone    string         `json:"contact_phone"`
	AddressLine     string         `json:"address_line"`
	City            string         `json:"city"`
	State           string         `json:"state"`
	CountryCode     string         `json:"country_code"`
	Price           *float64       `json:"price"`
	CurrencyCode    string         `json:"currency_code"`
	PricingUnit     string         `json:"pricing_unit"`
	Capacity        int            `json:"capacity"`
	MediaURLs       []string       `json:"media_urls"`
	Attributes      map[string]any `json:"attributes"`
	Latitude        *float64       `json:"latitude"`
	Longitude       *float64       `json:"longitude"`
	ServiceRadiusKM *float64       `json:"service_radius_km"`
	IsMobileService bool           `json:"is_mobile_service"`
	IsAvailableNow  bool           `json:"is_available_now"`
}

func validListingType(t string) bool {
	switch t {
	case "hotel", "short_let", "car_rental", "car_wash", "mechanic", "plumber", "carpenter", "fuel_station", "food_vendor", "artisan", "shop_rental", "property", "land":
		return true
	}
	return false
}
func directBookingType(t string) bool {
	switch t {
	case "hotel", "short_let", "car_rental", "car_wash", "mechanic", "plumber", "carpenter", "fuel_station", "food_vendor", "artisan":
		return true
	}
	return false
}

func validateListing(req listingPayload) error {
	req.ListingType = strings.ToLower(strings.TrimSpace(req.ListingType))
	if !validListingType(req.ListingType) {
		return fmt.Errorf("unsupported listing_type")
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Description) == "" || strings.TrimSpace(req.City) == "" {
		return fmt.Errorf("title, description, and city are required")
	}
	if len(req.MediaURLs) == 0 {
		return fmt.Errorf("at least one listing image is required")
	}
	if len(req.MediaURLs) > 20 {
		return fmt.Errorf("a listing can have at most 20 images")
	}
	for _, image := range req.MediaURLs {
		if !strings.HasPrefix(image, "https://") && !strings.HasPrefix(image, "/api/v1/public/images/view/") {
			return fmt.Errorf("listing images must use approved HTTPS storage")
		}
	}
	if req.Price != nil && (*req.Price < 0 || math.IsNaN(*req.Price) || math.IsInf(*req.Price, 0)) {
		return fmt.Errorf("price must be a valid nonnegative amount")
	}
	if mode, present := req.Attributes["price_mode"]; present {
		switch mode {
		case "fixed":
			if req.Price == nil {
				return fmt.Errorf("enter the set price")
			}
		case "from":
			if req.Price == nil || *req.Price <= 0 {
				return fmt.Errorf("enter a starting price greater than zero")
			}
		case "quote":
			if req.Price != nil {
				return fmt.Errorf("leave the price empty when the job needs a quote")
			}
		default:
			return fmt.Errorf("choose fixed, from, or quote pricing")
		}
	}
	if notes, present := req.Attributes["price_notes"]; present {
		text, valid := notes.(string)
		if !valid || len([]rune(text)) > 500 {
			return fmt.Errorf("price notes must be text of at most 500 characters")
		}
	}
	// What the customer gets and when the provider works, shown on the service page.
	if raw, present := req.Attributes["includes"]; present {
		list, valid := raw.([]any)
		if !valid || len(list) > 20 {
			return fmt.Errorf("list at most 20 things that are included")
		}
		for _, item := range list {
			text, ok := item.(string)
			if !ok || len([]rune(text)) > 120 {
				return fmt.Errorf("each included item must be text of at most 120 characters")
			}
		}
	}
	if raw, present := req.Attributes["working_hours"]; present {
		text, valid := raw.(string)
		if !valid || len([]rune(text)) > 200 {
			return fmt.Errorf("working days and hours must be text of at most 200 characters")
		}
	}
	if directBookingType(req.ListingType) && (req.Latitude == nil || req.Longitude == nil) {
		return fmt.Errorf("capture the service location before saving this listing")
	}
	if (req.Latitude == nil) != (req.Longitude == nil) {
		return fmt.Errorf("latitude and longitude must be supplied together")
	}
	if req.Latitude != nil && (*req.Latitude < -90 || *req.Latitude > 90 || *req.Longitude < -180 || *req.Longitude > 180) {
		return fmt.Errorf("invalid service coordinates")
	}
	if req.ServiceRadiusKM != nil && (*req.ServiceRadiusKM <= 0 || *req.ServiceRadiusKM > 500) {
		return fmt.Errorf("service_radius_km must be between 0 and 500")
	}
	return nil
}

func (m *ProviderMarketplaceController) CreateListing(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.NewError(fiber.StatusForbidden, "provider access required")
	}
	_, canOfferServices, err := m.providerCapabilities(c.Context(), providerID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if !canOfferServices {
		return fiber.NewError(fiber.StatusForbidden, "this provider profile is registered for products, not service listings")
	}
	var req listingPayload
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid listing")
	}
	if err := validateListing(req); err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	listingLimit, err := m.providerListingLimit(c.Context(), providerID)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusPaymentRequired, "an active provider subscription is required to create listings")
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	var listingCount int
	if err := m.db.QueryRow(c.Context(), `SELECT (SELECT count(*) FROM provider_listings WHERE provider_id=$1::uuid AND status<>'archived')+(SELECT count(*) FROM products WHERE provider_id=$1::uuid AND moderation_status<>'archived')`, providerID).Scan(&listingCount); err != nil {
		return fiber.ErrInternalServerError
	}
	if listingCount >= listingLimit {
		return fiber.NewError(fiber.StatusConflict, "the active subscription plan listing limit has been reached")
	}
	if req.Capacity < 1 {
		req.Capacity = 1
	}
	if req.CurrencyCode == "" {
		req.CurrencyCode = "NGN"
	}
	attrs, _ := json.Marshal(req.Attributes)
	id := uuid.New()
	slug := marketplaceSlug(req.Title) + "-" + strings.ToLower(id.String()[:8])
	_, err = m.db.Exec(c.Context(), `INSERT INTO provider_listings(id,provider_id,listing_type,title,slug,description,category,contact_email,contact_phone,address_line,city,state,country_code,price,currency_code,pricing_unit,capacity,media_urls,attributes,latitude,longitude,service_radius_km,is_mobile_service,is_available_now) VALUES($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,COALESCE(NULLIF($13,''),'NG'),$14,COALESCE(NULLIF($15,''),'NGN'),$16,$17,$18,$19::jsonb,$20,$21,$22,$23,$24)`, id, providerID, strings.ToLower(strings.TrimSpace(req.ListingType)), strings.TrimSpace(req.Title), slug, strings.TrimSpace(req.Description), strings.TrimSpace(req.Category), strings.TrimSpace(req.ContactEmail), strings.TrimSpace(req.ContactPhone), strings.TrimSpace(req.AddressLine), strings.TrimSpace(req.City), strings.TrimSpace(req.State), strings.ToUpper(strings.TrimSpace(req.CountryCode)), req.Price, strings.ToUpper(strings.TrimSpace(req.CurrencyCode)), strings.TrimSpace(req.PricingUnit), req.Capacity, req.MediaURLs, attrs, req.Latitude, req.Longitude, req.ServiceRadiusKM, req.IsMobileService, req.IsAvailableNow)
	if err != nil {
		if capacityErr := providerCapacityError(err); capacityErr != nil {
			return capacityErr
		}
		log.Printf("provider listing insert failed provider_id=%s listing_type=%s: %v", providerID, req.ListingType, err)
		return fiber.NewError(fiber.StatusInternalServerError, "could not create listing")
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id, "slug": slug, "status": "draft"})
}

func (m *ProviderMarketplaceController) UpdateListing(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	var req listingPayload
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	if err := validateListing(req); err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	if req.Capacity < 1 {
		req.Capacity = 1
	}
	if req.CurrencyCode == "" {
		req.CurrencyCode = "NGN"
	}
	attrs, _ := json.Marshal(req.Attributes)
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_listings SET listing_type=$3,title=$4,description=$5,category=$6,contact_email=$7,contact_phone=$8,address_line=$9,city=$10,state=$11,country_code=COALESCE(NULLIF($12,''),'NG'),price=$13,currency_code=COALESCE(NULLIF($14,''),'NGN'),pricing_unit=$15,capacity=$16,media_urls=$17,attributes=$18::jsonb,latitude=$19,longitude=$20,service_radius_km=$21,is_mobile_service=$22,is_available_now=$23,status=CASE WHEN status IN ('pending','approved') THEN 'pending' ELSE status END,moderation_notes='',updated_at=now() WHERE id=$1::uuid AND provider_id=$2::uuid AND status<>'archived'`, c.Params("listing_id"), providerID, strings.ToLower(strings.TrimSpace(req.ListingType)), strings.TrimSpace(req.Title), strings.TrimSpace(req.Description), strings.TrimSpace(req.Category), strings.TrimSpace(req.ContactEmail), strings.TrimSpace(req.ContactPhone), strings.TrimSpace(req.AddressLine), strings.TrimSpace(req.City), strings.TrimSpace(req.State), strings.ToUpper(strings.TrimSpace(req.CountryCode)), req.Price, strings.ToUpper(strings.TrimSpace(req.CurrencyCode)), strings.TrimSpace(req.PricingUnit), req.Capacity, req.MediaURLs, attrs, req.Latitude, req.Longitude, req.ServiceRadiusKM, req.IsMobileService, req.IsAvailableNow)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.ErrNotFound
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) ArchiveListing(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_listings SET status='archived',updated_at=now() WHERE id=$1::uuid AND provider_id=$2::uuid AND status<>'archived'`, c.Params("listing_id"), providerID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.ErrNotFound
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) SubmitListing(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	if err := m.requirePublishingEligibility(c.Context(), providerID); err != nil {
		return err
	}
	if _, err := m.providerListingLimit(c.Context(), providerID); err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusPaymentRequired, "an active provider subscription is required to publish listings")
	} else if err != nil {
		return fiber.ErrInternalServerError
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_listings SET status='pending',updated_at=now() WHERE id=$1::uuid AND provider_id=$2::uuid AND status IN ('draft','rejected') AND (listing_type NOT IN ('hotel','short_let','car_rental','car_wash','mechanic','plumber','carpenter','fuel_station','food_vendor','artisan') OR (latitude IS NOT NULL AND longitude IS NOT NULL))`, c.Params("listing_id"), providerID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusConflict, "listing cannot be submitted; service listings require a captured location")
	}
	var title, business string
	if m.db.QueryRow(c.Context(), `SELECT l.title,p.business_name FROM provider_listings l JOIN provider_organizations p ON p.id=l.provider_id WHERE l.id=$1::uuid`, c.Params("listing_id")).Scan(&title, &business) == nil {
		m.queueAdminMarketplaceEmail(c.Context(), "Service listing awaiting review", business+" submitted "+title+" for moderation.", "listing-submitted:"+c.Params("listing_id"))
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) ListMyListings(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	return m.listListings(c, "provider", providerID)
}

func (m *ProviderMarketplaceController) ListPublicListings(c *fiber.Ctx) error {
	c.Locals("public_provider_media", true)
	return m.listListings(c, "public", "")
}

// ListNearbyListings performs an indexed bounding-box prefilter before the
// Haversine calculation. This keeps the expensive distance calculation bounded
// as the marketplace grows and returns no unbounded totals.
func (m *ProviderMarketplaceController) ListNearbyListings(c *fiber.Ctx) error {
	c.Locals("public_provider_media", true)
	latitude, err := strconv.ParseFloat(c.Query("latitude"), 64)
	if err != nil || latitude < -90 || latitude > 90 {
		return fiber.NewError(fiber.StatusBadRequest, "valid latitude is required")
	}
	longitude, err := strconv.ParseFloat(c.Query("longitude"), 64)
	if err != nil || longitude < -180 || longitude > 180 {
		return fiber.NewError(fiber.StatusBadRequest, "valid longitude is required")
	}
	radius := 25.0
	if raw := strings.TrimSpace(c.Query("radius_km")); raw != "" {
		radius, err = strconv.ParseFloat(raw, 64)
		if err != nil || radius <= 0 || radius > 200 {
			return fiber.NewError(fiber.StatusBadRequest, "radius_km must be between 0 and 200")
		}
	}
	limit := marketplaceLimit(c)
	latDelta := radius / 111.32
	lonScale := math.Abs(math.Cos(latitude * math.Pi / 180))
	if lonScale < 0.01 {
		lonScale = 0.01
	}
	lonDelta := radius / (111.32 * lonScale)
	listingType := strings.ToLower(strings.TrimSpace(c.Query("type")))
	search := serviceSearchTerm(c.Query("search"))
	availableOnly := strings.EqualFold(c.Query("available_now"), "true")
	minRating, err := serviceMinimumRating(c.Query("min_rating"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	rows, err := m.db.Query(c.Context(), `WITH candidates AS (
		SELECT l.id::text,l.provider_id::text,p.business_name,l.listing_type,l.title,l.description,l.category,
			l.address_line,l.city,l.state,l.country_code,l.price,l.currency_code,l.pricing_unit,l.media_urls,
			l.latitude::float8,l.longitude::float8,l.service_radius_km::float8,l.is_mobile_service,l.is_available_now,
			l.review_count,l.review_rating_sum,l.attributes,
			6371 * 2 * asin(sqrt(power(sin(radians((l.latitude::float8-$1::float8)/2)),2)+cos(radians($1::float8))*cos(radians(l.latitude::float8))*power(sin(radians((l.longitude::float8-$2::float8)/2)),2))) AS distance_km
		FROM provider_listings l JOIN provider_organizations p ON p.id=l.provider_id
		WHERE l.plan_slot<=COALESCE((SELECT listing_limit FROM provider_public_identity WHERE provider_id=l.provider_id),1) AND l.status='approved' AND p.verification_status='approved' AND p.is_active=true
		  AND EXISTS(SELECT 1 FROM countries_config market WHERE market.country_code=l.country_code AND market.currency_code=l.currency_code AND market.is_active=true AND 'flutterwave'=ANY(market.active_payment_gateways))
		  AND ($12::boolean OR EXISTS(SELECT 1 FROM provider_subscriptions s WHERE s.provider_id=p.id AND s.status='active' AND s.current_period_end>now()))
		  AND l.latitude BETWEEN $3 AND $4 AND l.longitude BETWEEN $5 AND $6
		  AND ($7='' OR l.listing_type=$7) AND (NOT $8 OR l.is_available_now=true)
		  AND ($13::float8=0 OR (l.review_count>0 AND l.review_rating_sum::float8/l.review_count >= $13))
		  AND ($9='' OR NOT EXISTS (SELECT 1 FROM unnest($14::text[]) w WHERE (l.title||' '||l.description||' '||l.category||' '||p.business_name||' '||l.city||' '||l.state) NOT ILIKE '%%'||w||'%%') OR ($9='driver' AND (lower(l.category) LIKE '%driver%' OR lower(l.category) LIKE '%chauffeur%' OR lower(l.category) LIKE '%taxi%')))
	)
	SELECT * FROM candidates WHERE distance_km <= $10 AND (NOT is_mobile_service OR service_radius_km IS NULL OR distance_km <= service_radius_km)
	ORDER BY COALESCE((SELECT i.verified AND i.paid_active FROM provider_public_identity i WHERE i.provider_id=(SELECT l.provider_id FROM provider_listings l WHERE l.id=candidates.id::uuid)),false) DESC,distance_km ASC,id ASC LIMIT $11`, latitude, longitude, latitude-latDelta, latitude+latDelta, longitude-lonDelta, longitude+lonDelta, listingType, availableOnly, search, radius, limit+1, !m.subscriptionsRequired(), minRating, serviceSearchWords(search))
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "nearby services unavailable")
	}
	defer rows.Close()
	items := make([]fiber.Map, 0, limit)
	for rows.Next() {
		var id, pid, business, lt, title, description, category, address, city, state, country, currency, unit string
		var price, lat, lon, serviceRadius *float64
		var media []string
		var mobile, available bool
		var reviewCount, reviewRatingSum int
		var distance float64
		var attrs []byte
		if err := rows.Scan(&id, &pid, &business, &lt, &title, &description, &category, &address, &city, &state, &country, &price, &currency, &unit, &media, &lat, &lon, &serviceRadius, &mobile, &available, &reviewCount, &reviewRatingSum, &attrs, &distance); err != nil {
			return fiber.ErrInternalServerError
		}
		if len(items) == limit {
			break
		}
		rating := 0.0
		if reviewCount > 0 {
			rating = math.Round((float64(reviewRatingSum)/float64(reviewCount))*10) / 10
		}
		var attributes map[string]any
		_ = json.Unmarshal(attrs, &attributes)
		items = append(items, fiber.Map{"id": id, "provider_id": pid, "provider_name": business, "listing_type": lt, "title": title, "description": description, "category": category, "address_line": address, "city": city, "state": state, "country_code": country, "price": price, "currency_code": currency, "pricing_unit": unit, "media_urls": media, "attributes": attributes, "latitude": lat, "longitude": lon, "service_radius_km": serviceRadius, "is_mobile_service": mobile, "is_available_now": available, "distance_km": math.Round(distance*10) / 10, "direct_booking": directBookingType(lt), "review_count": reviewCount, "average_rating": rating})
	}
	if err := rows.Err(); err != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	return providerIdentityJSON(c, m.db, fiber.Map{"items": items, "has_more": len(items) == limit}, m.s3)
}

func (m *ProviderMarketplaceController) listListings(c *fiber.Ctx, scope, providerID string) error {
	minRating, err := serviceMinimumRating(c.Query("min_rating"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	limit := marketplaceLimit(c)
	cursorTime, cursorID, err := decodeMarketplaceCursor(c.Query("cursor"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
	}
	listingType := strings.ToLower(strings.TrimSpace(c.Query("type")))
	search := serviceSearchTerm(c.Query("search"))
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	category := strings.TrimSpace(c.Query("category"))
	exclude := strings.TrimSpace(c.Query("exclude"))
	if len(category) > 100 || (exclude != "" && uuid.Validate(exclude) != nil) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid related service filter")
	}
	// Use the same verified paid period and retained-publication allowance as
	// product discovery. The visibility floor never authorizes new listings.
	// Whole-row JSON and edit revisions are needed only for admin moderation.
	// Reuse eligibility once per provider within this statement. Non-empty
	// searches otherwise repeat the identity view across matching listings.
	// CacheDescribe keeps custom plans without reusable named statements.
	rows, err := m.db.Query(c.Context(), `WITH discovery_identity AS MATERIALIZED (SELECT provider_id,paid_active,listing_limit,badge_tier FROM provider_public_identity) SELECT l.id::text,l.provider_id::text,p.business_name,l.listing_type,l.title,l.slug,l.description,l.category,l.address_line,l.city,l.state,l.country_code,l.price,l.currency_code,l.pricing_unit,l.capacity,l.media_urls,l.attributes,l.status,l.moderation_notes,l.published_at,l.created_at,($9::boolean OR COALESCE(s.paid_active,false)),l.latitude::float8,l.longitude::float8,l.service_radius_km::float8,l.is_mobile_service,l.is_available_now,l.review_count,l.review_rating_sum,CASE WHEN $3='admin' THEN to_jsonb(l)->'approved_snapshot' ELSE NULL END,CASE WHEN $3='admin' THEN to_jsonb(l) ELSE NULL END,CASE WHEN $3='admin' THEN COALESCE((to_jsonb(l)->>'content_revision')::bigint,0) ELSE 0::bigint END,CASE WHEN $3='public' THEN COALESCE(s.visibility_rank,0) ELSE 0 END FROM provider_listings l JOIN provider_organizations p ON p.id=l.provider_id LEFT JOIN (SELECT provider_id,paid_active,listing_limit AS post_limit,CASE badge_tier WHEN 'bronze' THEN 1 WHEN 'silver' THEN 2 WHEN 'gold' THEN 3 WHEN 'diamond' THEN 4 ELSE 0 END visibility_rank FROM discovery_identity) s ON s.provider_id=p.id WHERE ($12='' OR lower(trim(l.category))=lower($12)) AND ($13='' OR l.id<>NULLIF($13,'')::uuid) AND ($1='' OR l.listing_type=$1) AND ($2='' OR NOT EXISTS (SELECT 1 FROM unnest($14::text[]) w WHERE (l.title||' '||l.description||' '||l.category||' '||l.city||' '||l.state) NOT ILIKE '%%'||w||'%%') OR ($2='driver' AND (lower(l.category) LIKE '%driver%' OR lower(l.category) LIKE '%chauffeur%' OR lower(l.category) LIKE '%taxi%'))) AND ($3<>'public' OR (l.plan_slot<=COALESCE(s.post_limit,1) AND l.status='approved' AND p.verification_status='approved' AND p.is_active=true AND ($9::boolean OR COALESCE(s.paid_active,false)) AND EXISTS(SELECT 1 FROM countries_config market WHERE market.country_code=l.country_code AND market.currency_code=l.currency_code AND market.is_active=true AND 'flutterwave'=ANY(market.active_payment_gateways)))) AND ($3<>'provider' OR l.provider_id=NULLIF($4,'')::uuid) AND ($5='' OR l.status=$5) AND ($10::float8=0 OR (l.review_count>0 AND l.review_rating_sum::float8/l.review_count >= $10)) AND ($6::timestamptz IS NULL OR (CASE WHEN $3='public' THEN COALESCE(s.visibility_rank,0) ELSE 0 END,l.created_at,l.id)<($11::int,$6,$7::uuid)) ORDER BY CASE WHEN $3='public' THEN COALESCE(s.visibility_rank,0) ELSE 0 END DESC,l.created_at DESC,l.id DESC LIMIT $8`, pgx.QueryExecModeCacheDescribe, listingType, search, scope, providerID, status, cursorTime, cursorID, limit+1, !m.subscriptionsRequired(), minRating, promotedCursorRank(c.Query("cursor")), category, exclude, serviceSearchWords(search))
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "listings unavailable")
	}
	defer rows.Close()
	items := make([]fiber.Map, 0, limit)
	next := ""
	var lastCreated time.Time
	var lastID string
	var lastPaid int
	for rows.Next() {
		var id, pid, business, lt, title, slug, desc, category, address, city, state, country, currency, unit, lstatus string
		var moderationNotes *string
		var reviewBaseline, reviewCurrent []byte
		var contentRevision int64
		var price *float64
		var capacity int
		var media []string
		var attrs []byte
		var published *time.Time
		var created time.Time
		var subscribed bool
		var paidPriority int
		var latitude, longitude, radius *float64
		var mobile, available bool
		var reviewCount, reviewRatingSum int
		if err := rows.Scan(&id, &pid, &business, &lt, &title, &slug, &desc, &category, &address, &city, &state, &country, &price, &currency, &unit, &capacity, &media, &attrs, &lstatus, &moderationNotes, &published, &created, &subscribed, &latitude, &longitude, &radius, &mobile, &available, &reviewCount, &reviewRatingSum, &reviewBaseline, &reviewCurrent, &contentRevision, &paidPriority); err != nil {
			return fiber.ErrInternalServerError
		}
		if len(items) == limit {
			next = encodeRankedCursor(lastCreated, lastID, lastPaid)
			break
		}
		var attributes map[string]any
		_ = json.Unmarshal(attrs, &attributes)
		items = append(items, fiber.Map{"id": id, "provider_id": pid, "provider_name": business, "listing_type": lt, "title": title, "slug": slug, "description": desc, "category": category, "address_line": address, "city": city, "state": state, "country_code": country, "price": price, "currency_code": currency, "pricing_unit": unit, "capacity": capacity, "media_urls": media, "attributes": attributes, "status": lstatus, "moderation_notes": moderationNotes, "published_at": published, "created_at": created, "contact_available": subscribed, "latitude": latitude, "longitude": longitude, "service_radius_km": radius, "is_mobile_service": mobile, "is_available_now": available, "review_count": reviewCount, "average_rating": serviceAverageRating(reviewCount, reviewRatingSum), "direct_booking": directBookingType(lt), "safety_warning": func() string {
			if lt == "property" || lt == "land" || lt == "shop_rental" {
				return propertySafetyWarning
			}
			return ""
		}()})
		if scope == "admin" {
			item := items[len(items)-1]
			item["content_revision"] = contentRevision
			item["has_approved_baseline"] = len(reviewBaseline) > 0 && string(reviewBaseline) != "null"
			item["changes_since_approval"] = listingEdits(reviewBaseline, reviewCurrent)
		}
		lastCreated, lastID, lastPaid = created, id, paidPriority
	}
	if err := rows.Err(); err != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	return providerIdentityJSON(c, m.db, fiber.Map{"items": items, "next_cursor": next, "has_more": next != ""}, m.s3)
}

func (m *ProviderMarketplaceController) GetPublicListing(c *fiber.Ctx) error {
	c.Locals("public_provider_media", true)
	var id, pid, business, lt, title, slug, desc, category, address, city, state, country, currency, unit string
	var price *float64
	var capacity int
	var media []string
	var attrs []byte
	var latitude, longitude, radius *float64
	var mobile, available bool
	var reviewCount, reviewRatingSum int
	err := m.db.QueryRow(c.Context(), `SELECT l.id::text,l.provider_id::text,p.business_name,l.listing_type,l.title,l.slug,l.description,l.category,l.address_line,l.city,l.state,l.country_code,l.price,l.currency_code,l.pricing_unit,l.capacity,l.media_urls,l.attributes,l.latitude::float8,l.longitude::float8,l.service_radius_km::float8,l.is_mobile_service,l.is_available_now,l.review_count,l.review_rating_sum FROM provider_listings l JOIN provider_organizations p ON p.id=l.provider_id WHERE l.id=$1::uuid AND l.status='approved' AND p.verification_status='approved' AND p.is_active=true AND EXISTS(SELECT 1 FROM countries_config market WHERE market.country_code=l.country_code AND market.currency_code=l.currency_code AND market.is_active=true AND 'flutterwave'=ANY(market.active_payment_gateways)) AND ($2::boolean OR EXISTS(SELECT 1 FROM provider_subscriptions s WHERE s.provider_id=p.id AND s.status='active' AND s.current_period_end>now()))`, c.Params("listing_id"), !m.subscriptionsRequired()).Scan(&id, &pid, &business, &lt, &title, &slug, &desc, &category, &address, &city, &state, &country, &price, &currency, &unit, &capacity, &media, &attrs, &latitude, &longitude, &radius, &mobile, &available, &reviewCount, &reviewRatingSum)
	if err == pgx.ErrNoRows {
		return fiber.ErrNotFound
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	var attributes map[string]any
	_ = json.Unmarshal(attrs, &attributes)
	return providerIdentityJSON(c, m.db, fiber.Map{"id": id, "provider_id": pid, "provider_name": business, "listing_type": lt, "title": title, "slug": slug, "description": desc, "category": category, "address_line": address, "city": city, "state": state, "country_code": country, "price": price, "currency_code": currency, "pricing_unit": unit, "capacity": capacity, "media_urls": media, "attributes": attributes, "latitude": latitude, "longitude": longitude, "service_radius_km": radius, "is_mobile_service": mobile, "is_available_now": available, "review_count": reviewCount, "average_rating": serviceAverageRating(reviewCount, reviewRatingSum), "direct_booking": directBookingType(lt), "safety_warning": func() string {
		if !directBookingType(lt) {
			return propertySafetyWarning
		}
		return ""
	}()}, m.s3)
}

func (m *ProviderMarketplaceController) RevealContact(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	var req struct {
		SafetyAcknowledged bool `json:"safety_acknowledged"`
	}
	_ = c.BodyParser(&req)
	var providerID, lt, email, phone string
	err := m.db.QueryRow(c.Context(), `SELECT l.provider_id::text,l.listing_type,COALESCE(NULLIF(l.contact_email,''),p.contact_email),COALESCE(NULLIF(l.contact_phone,''),p.contact_phone) FROM provider_listings l JOIN provider_organizations p ON p.id=l.provider_id WHERE l.id=$1::uuid AND l.status='approved' AND p.verification_status='approved' AND p.is_active=true AND EXISTS(SELECT 1 FROM countries_config market WHERE market.country_code=l.country_code AND market.currency_code=l.currency_code AND market.is_active=true AND 'flutterwave'=ANY(market.active_payment_gateways)) AND ($2::boolean OR EXISTS(SELECT 1 FROM provider_subscriptions s WHERE s.provider_id=p.id AND s.status='active' AND s.current_period_end>now()))`, c.Params("listing_id"), !m.subscriptionsRequired()).Scan(&providerID, &lt, &email, &phone)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusPaymentRequired, "provider contact is unavailable until the provider is eligible")
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	requiresAck := lt == "property" || lt == "land" || lt == "shop_rental"
	if requiresAck && !req.SafetyAcknowledged {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{"code": "SAFETY_ACK_REQUIRED", "message": propertySafetyWarning})
	}
	_, err = m.db.Exec(c.Context(), `INSERT INTO provider_contact_reveals(listing_id,provider_id,user_id,safety_acknowledged) VALUES($1::uuid,$2::uuid,$3::uuid,$4)`, c.Params("listing_id"), providerID, userID, req.SafetyAcknowledged)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"email": email, "phone": phone, "safety_warning": func() string {
		if requiresAck {
			return propertySafetyWarning
		}
		return ""
	}()})
}

func (m *ProviderMarketplaceController) CreateRequest(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	var req struct {
		RequestType    string     `json:"request_type"`
		SlotID         string     `json:"slot_id"`
		Message        string     `json:"message"`
		IdempotencyKey string     `json:"idempotency_key"`
		StartsAt       *time.Time `json:"starts_at"`
		EndsAt         *time.Time `json:"ends_at"`
		PartySize      int        `json:"party_size"`
		FlightRouteID  string     `json:"flight_route_id"`
		TravelDate     string     `json:"travel_date"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request")
	}
	if req.PartySize < 1 {
		req.PartySize = 1
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "idempotency_key is required")
	}
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	var existingID, existingStatus string
	err = tx.QueryRow(c.Context(), `SELECT id::text,status FROM provider_requests WHERE user_id=$1::uuid AND idempotency_key=$2`, userID, strings.TrimSpace(req.IdempotencyKey)).Scan(&existingID, &existingStatus)
	if err == nil {
		return c.JSON(fiber.Map{"id": existingID, "status": existingStatus, "idempotent_replay": true})
	}
	if err != pgx.ErrNoRows {
		return fiber.ErrInternalServerError
	}
	var providerID, lt, listingTitle, buyerName, buyerEmail, buyerPhone string
	err = tx.QueryRow(c.Context(), `SELECT l.provider_id::text,l.listing_type,l.title,u.full_name,u.email,COALESCE(u.phone,'') FROM provider_listings l JOIN provider_organizations p ON p.id=l.provider_id JOIN users u ON u.id=$2::uuid WHERE l.id=$1::uuid AND l.status='approved' AND p.verification_status='approved' AND p.is_active=true AND EXISTS(SELECT 1 FROM countries_config market WHERE market.country_code=l.country_code AND market.currency_code=l.currency_code AND market.is_active=true AND 'flutterwave'=ANY(market.active_payment_gateways)) AND ($3::boolean OR EXISTS(SELECT 1 FROM provider_subscriptions s WHERE s.provider_id=p.id AND s.status='active' AND s.current_period_end>now()))`, c.Params("listing_id"), userID, !m.subscriptionsRequired()).Scan(&providerID, &lt, &listingTitle, &buyerName, &buyerEmail, &buyerPhone)
	if err != nil {
		return fiber.ErrNotFound
	}
	// Bookings and enquiries also open a business chat; they obey the same rule.
	if err = independentBusinessContact(c.Context(), tx, providerID, userID); err != nil {
		return err
	}
	wanted := strings.ToLower(strings.TrimSpace(req.RequestType))
	var flight *flightRequest
	if strings.TrimSpace(req.FlightRouteID) != "" {
		if err := m.flightsClosed(); err != nil {
			return err
		}
		if len([]rune(req.Message)) > 500 {
			return fiber.NewError(422, "Write a shorter note")
		}
		built, flightErr := buildFlightRequest(c.Context(), tx, c.Params("listing_id"), userID, strings.TrimSpace(req.FlightRouteID), strings.TrimSpace(req.TravelDate), req.PartySize, time.Now())
		if flightErr != nil {
			return flightErr
		}
		flight = &built
		req.Message = built.text(strings.TrimSpace(req.Message))
		wanted = "enquiry"
		if directBookingType(lt) {
			wanted = "booking"
		}
	}
	if directBookingType(lt) {
		if wanted != "booking" && wanted != "appointment" {
			return fiber.NewError(fiber.StatusUnprocessableEntity, "this service accepts booking or appointment requests")
		}
	} else if wanted != "inspection" && wanted != "enquiry" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "property, land, and shop listings are enquiry-only")
	}
	var slot any = nil
	if strings.TrimSpace(req.SlotID) != "" {
		slot = req.SlotID
		tag, err := tx.Exec(c.Context(), `UPDATE provider_availability_slots SET remaining=remaining-$2 WHERE id=$1::uuid AND listing_id=$3::uuid AND status='open' AND remaining>=$2`, req.SlotID, req.PartySize, c.Params("listing_id"))
		if err != nil {
			return fiber.ErrInternalServerError
		}
		if tag.RowsAffected() == 0 {
			return fiber.NewError(fiber.StatusConflict, "selected availability is no longer available")
		}
	}
	var requestID string
	searchText := strings.TrimSpace(strings.Join([]string{listingTitle, wanted, req.Message, buyerName, buyerEmail, buyerPhone}, " "))
	err = tx.QueryRow(c.Context(), `INSERT INTO provider_requests(listing_id,provider_id,user_id,request_type,slot_id,starts_at,ends_at,party_size,message,search_text,idempotency_key) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5::uuid,$6,$7,$8,$9,$10,$11) ON CONFLICT(user_id,idempotency_key) DO NOTHING RETURNING id::text`, c.Params("listing_id"), providerID, userID, wanted, slot, req.StartsAt, req.EndsAt, req.PartySize, strings.TrimSpace(req.Message), searchText, strings.TrimSpace(req.IdempotencyKey)).Scan(&requestID)
	if err == pgx.ErrNoRows {
		_ = tx.Rollback(c.Context())
		if lookupErr := m.db.QueryRow(c.Context(), `SELECT id::text,status FROM provider_requests WHERE user_id=$1::uuid AND idempotency_key=$2`, userID, strings.TrimSpace(req.IdempotencyKey)).Scan(&existingID, &existingStatus); lookupErr != nil {
			return fiber.ErrConflict
		}
		return c.JSON(fiber.Map{"id": existingID, "status": existingStatus, "idempotent_replay": true})
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if flight != nil {
		encoded, _ := json.Marshal(flight)
		if _, err = tx.Exec(c.Context(), `UPDATE provider_requests SET flight=$2::jsonb WHERE id=$1::uuid`, requestID, encoded); err != nil {
			return fiber.ErrInternalServerError
		}
	}
	conversationID, err := linkRequestConversation(c.Context(), tx, requestID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if err = tx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	m.queueProviderActivity(c.Context(), providerID, c.Params("listing_id"), "request_created", "New buyer request", buyerName+" sent a "+wanted+" for "+listingTitle+".", "provider-request:"+requestID, map[string]any{"request_id": requestID, "conversation_id": conversationID, "request_type": wanted, "listing_title": listingTitle})
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": requestID, "status": "pending", "conversation_id": conversationID})
}

func (m *ProviderMarketplaceController) ListAvailability(c *fiber.Ctx) error {
	rows, err := m.db.Query(c.Context(), `SELECT id::text,starts_at,ends_at,capacity,remaining FROM provider_availability_slots WHERE listing_id=$1::uuid AND status='open' AND remaining>0 AND ends_at>now() ORDER BY starts_at,id LIMIT 200`, c.Params("listing_id"))
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []fiber.Map{}
	for rows.Next() {
		var id string
		var startsAt, endsAt time.Time
		var capacity, remaining int
		if err := rows.Scan(&id, &startsAt, &endsAt, &capacity, &remaining); err != nil {
			return fiber.ErrInternalServerError
		}
		items = append(items, fiber.Map{"id": id, "starts_at": startsAt, "ends_at": endsAt, "capacity": capacity, "remaining": remaining})
	}
	return c.JSON(fiber.Map{"items": items})
}

func (m *ProviderMarketplaceController) UpsertAvailability(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	var req struct {
		StartsAt time.Time `json:"starts_at"`
		EndsAt   time.Time `json:"ends_at"`
		Capacity int       `json:"capacity"`
		Status   string    `json:"status"`
	}
	if err := c.BodyParser(&req); err != nil || req.StartsAt.IsZero() || !req.EndsAt.After(req.StartsAt) {
		return fiber.NewError(fiber.StatusBadRequest, "valid starts_at and ends_at are required")
	}
	if req.Capacity < 1 {
		req.Capacity = 1
	}
	if req.Status == "" {
		req.Status = "open"
	}
	if req.Status != "open" && req.Status != "blocked" && req.Status != "closed" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "invalid availability status")
	}
	var id string
	err = m.db.QueryRow(c.Context(), `INSERT INTO provider_availability_slots(listing_id,starts_at,ends_at,capacity,remaining,status) SELECT l.id,$2,$3,$4,$4,$5 FROM provider_listings l WHERE l.id=$1::uuid AND l.provider_id=$6::uuid ON CONFLICT(listing_id,starts_at,ends_at) DO UPDATE SET capacity=EXCLUDED.capacity,remaining=GREATEST(EXCLUDED.capacity-(provider_availability_slots.capacity-provider_availability_slots.remaining),0),status=EXCLUDED.status RETURNING id::text`, c.Params("listing_id"), req.StartsAt, req.EndsAt, req.Capacity, req.Status, providerID).Scan(&id)
	if err == pgx.ErrNoRows {
		return fiber.ErrNotFound
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id})
}

func (m *ProviderMarketplaceController) ListMyRequests(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	return m.listRequests(c, "user", userID)
}

func (m *ProviderMarketplaceController) ListProviderRequests(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	return m.listRequests(c, "provider", providerID)
}

func (m *ProviderMarketplaceController) listRequests(c *fiber.Ctx, scope, ownerID string) error {
	limit := marketplaceLimit(c)
	cursorTime, cursorID, err := decodeMarketplaceCursor(c.Query("cursor"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
	}
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	search := strings.TrimSpace(c.Query("search"))
	var requestID any
	if raw := strings.TrimSpace(c.Query("request_id")); raw != "" {
		if uuid.Validate(raw) != nil {
			return fiber.ErrBadRequest
		}
		requestID = raw
	}
	rows, err := m.db.Query(c.Context(), `SELECT r.id::text,r.request_type,r.status,r.starts_at,r.ends_at,r.party_size,r.message,r.created_at,l.id::text,l.title,l.listing_type,p.business_name,u.full_name,u.email,COALESCE(u.phone,''),review.rating,review.review_text,to_jsonb(r)->'flight' FROM provider_requests r JOIN provider_listings l ON l.id=r.listing_id JOIN provider_organizations p ON p.id=r.provider_id JOIN users u ON u.id=r.user_id LEFT JOIN provider_listing_reviews review ON review.request_id=r.id WHERE (($1='user' AND r.user_id=$2::uuid) OR ($1='provider' AND r.provider_id=$2::uuid)) AND ($3='' OR r.status=$3) AND ($4='' OR r.search_text ILIKE '%%'||$4||'%%') AND ($5::timestamptz IS NULL OR (r.created_at,r.id)<($5,$6::uuid)) AND ($8::uuid IS NULL OR r.id=$8::uuid) ORDER BY r.created_at DESC,r.id DESC LIMIT $7`, scope, ownerID, status, search, cursorTime, cursorID, limit+1, requestID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []fiber.Map{}
	var lastCreated time.Time
	var lastID, next string
	for rows.Next() {
		var id, requestType, requestStatus, message, listingID, title, listingType, providerName, buyerName, buyerEmail, buyerPhone string
		var startsAt, endsAt *time.Time
		var partySize int
		var reviewRating *int
		var reviewText *string
		var createdAt time.Time
		var flight json.RawMessage
		if err := rows.Scan(&id, &requestType, &requestStatus, &startsAt, &endsAt, &partySize, &message, &createdAt, &listingID, &title, &listingType, &providerName, &buyerName, &buyerEmail, &buyerPhone, &reviewRating, &reviewText, &flight); err != nil {
			return fiber.ErrInternalServerError
		}
		if len(items) == limit {
			next = encodeMarketplaceCursor(lastCreated, lastID)
			break
		}
		item := fiber.Map{"id": id, "request_type": requestType, "status": requestStatus, "starts_at": startsAt, "ends_at": endsAt, "party_size": partySize, "message": message, "created_at": createdAt, "listing_id": listingID, "listing_title": title, "listing_type": listingType, "provider_name": providerName, "review_rating": reviewRating, "review_text": reviewText}
		if len(flight) > 0 && string(flight) != "null" {
			item["flight"] = flight
		}
		if scope == "provider" {
			item["buyer"] = fiber.Map{"full_name": buyerName, "email": buyerEmail, "phone": buyerPhone}
		}
		items = append(items, item)
		lastCreated, lastID = createdAt, id
	}
	if err := rows.Err(); err != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	return providerIdentityJSON(c, m.db, fiber.Map{"items": items, "next_cursor": next, "has_more": next != ""}, m.s3)
}

func (m *ProviderMarketplaceController) UpdateProviderRequest(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	req.Status = strings.ToLower(strings.TrimSpace(req.Status))
	if req.Status != "accepted" && req.Status != "rejected" && req.Status != "completed" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "status must be accepted, rejected, or completed")
	}
	var buyerID, listingID string
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	err = tx.QueryRow(c.Context(), `UPDATE provider_requests SET status=$1::text,updated_at=now() WHERE id=$2::uuid AND provider_id=$3::uuid AND (($1::text IN ('accepted','rejected') AND status='pending') OR ($1::text='completed' AND status='accepted')) RETURNING user_id::text,listing_id::text`, req.Status, c.Params("request_id"), providerID).Scan(&buyerID, &listingID)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusConflict, "request status has changed; reload and try again")
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	var hasFlight bool
	if err = tx.QueryRow(c.Context(), `SELECT COALESCE(jsonb_typeof(to_jsonb(r)->'flight')='object',false) FROM provider_requests r WHERE id=$1::uuid`, c.Params("request_id")).Scan(&hasFlight); err != nil {
		return fiber.ErrInternalServerError
	}
	flightAnswer := ""
	if hasFlight {
		if flightAnswer, err = answerFlight(c.Context(), tx, c.Params("request_id"), userID, req.Status); err != nil {
			return fiber.ErrInternalServerError
		}
	}
	if err = tx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	var listingTitle string
	_ = m.db.QueryRow(c.Context(), `SELECT title FROM provider_listings WHERE id=$1::uuid`, listingID).Scan(&listingTitle)
	message := "Your request for " + listingTitle + " was " + req.Status + "."
	if flightAnswer != "" {
		message = flightAnswer
	}
	if req.Status == "completed" {
		message += fmt.Sprintf(" Please rate the provider to help other customers. Your first review earns %d XP.", reviewRewardXP) + xpUsage
	}
	data, _ := json.Marshal(map[string]string{"request_id": c.Params("request_id"), "listing_id": listingID, "status": req.Status})
	_, _ = m.db.Exec(c.Context(), `INSERT INTO notifications(user_id,type,title,body,data,event_key) VALUES($1::uuid,'marketplace_request','Provider request updated',$2,$3::jsonb,$4) ON CONFLICT(event_key) WHERE event_key IS NOT NULL DO NOTHING`, buyerID, message, data, "provider-request-status:"+c.Params("request_id")+":"+req.Status)
	_ = services.QueueMarketplaceEmail(c.Context(), m.db, buyerID, "provider-request-email:"+c.Params("request_id")+":"+req.Status, map[string]string{"title": "Provider request updated", "body": message})
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) ListProviderNotifications(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	limit := marketplaceLimit(c)
	rows, err := m.db.Query(c.Context(), `SELECT id::text,event_type,metadata,read_at,created_at FROM provider_marketplace_events WHERE provider_id=$1::uuid ORDER BY created_at DESC,id DESC LIMIT $2`, providerID, limit)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := make([]fiber.Map, 0, limit)
	for rows.Next() {
		var id, eventType string
		var metadata []byte
		var readAt *time.Time
		var createdAt time.Time
		if rows.Scan(&id, &eventType, &metadata, &readAt, &createdAt) != nil {
			return fiber.ErrInternalServerError
		}
		var details map[string]any
		_ = json.Unmarshal(metadata, &details)
		items = append(items, fiber.Map{"id": id, "event_type": eventType, "metadata": details, "read_at": readAt, "created_at": createdAt})
	}
	var unread int
	_ = m.db.QueryRow(c.Context(), `SELECT COUNT(*) FROM provider_marketplace_events WHERE provider_id=$1::uuid AND read_at IS NULL`, providerID).Scan(&unread)
	return c.JSON(fiber.Map{"items": items, "unread_count": unread})
}

func (m *ProviderMarketplaceController) MarkProviderNotificationsRead(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	_, err = m.db.Exec(c.Context(), `UPDATE provider_marketplace_events SET read_at=COALESCE(read_at,now()) WHERE provider_id=$1::uuid AND read_at IS NULL`, providerID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) MarkProviderNotificationRead(c *fiber.Ctx) error {
	if _, err := uuid.Parse(c.Params("notification_id")); err != nil {
		return fiber.ErrBadRequest
	}
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_marketplace_events SET read_at=COALESCE(read_at,now()) WHERE id=$1::uuid AND provider_id=$2::uuid`, c.Params("notification_id"), providerID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.ErrNotFound
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) ListListingReviews(c *fiber.Ctx) error {
	limit := marketplaceLimit(c)
	cursorTime, cursorID, err := decodeMarketplaceCursor(c.Query("cursor"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
	}
	rows, err := m.db.Query(c.Context(), `SELECT review.id::text,review.rating,review.review_text,review.created_at,COALESCE(NULLIF(u.full_name,''),'ATL Xpres customer'),
		COALESCE((to_jsonb(review)->>'media_urls')::jsonb,'[]'::jsonb),(SELECT count(*) FROM review_helpful_votes v WHERE v.review_kind='service' AND v.review_id=review.id)
		FROM provider_listing_reviews review JOIN users u ON u.id=review.user_id
		JOIN provider_listings listing ON listing.id=review.listing_id
		WHERE review.listing_id=$1::uuid AND listing.status='approved' AND ($3::timestamptz IS NULL OR (review.created_at,review.id)<($3,$4::uuid))
		ORDER BY review.created_at DESC,review.id DESC LIMIT $2`, c.Params("listing_id"), limit+1, cursorTime, cursorID)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "reviews unavailable")
	}
	defer rows.Close()
	items := make([]fiber.Map, 0, limit)
	next := ""
	var lastCreated time.Time
	var lastID string
	for rows.Next() {
		var id, reviewText, name string
		var rating int
		var created time.Time
		var photos []string
		var helpful int
		if err := rows.Scan(&id, &rating, &reviewText, &created, &name, &photos, &helpful); err != nil {
			return fiber.ErrInternalServerError
		}
		if len(items) == limit {
			next = encodeMarketplaceCursor(lastCreated, lastID)
			break
		}
		lastCreated, lastID = created, id
		if photos == nil {
			photos = []string{}
		}
		items = append(items, fiber.Map{"id": id, "rating": rating, "review_text": reviewText, "created_at": created, "reviewer_name": name, "media_urls": photos, "helpful_count": helpful})
	}
	if err := rows.Err(); err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"items": items, "next_cursor": next, "has_more": next != ""})
}

func (m *ProviderMarketplaceController) UpsertListingReview(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	var req struct {
		RequestID  string `json:"request_id"`
		Rating     int    `json:"rating"`
		ReviewText string `json:"review_text"`
		MediaURLs  []string `json:"media_urls"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid review")
	}
	photos, photoErr := reviewPhotos(userID, req.MediaURLs)
	if photoErr != nil {
		return photoErr
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	if req.Rating < 1 || req.Rating > 5 {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "rating must be between 1 and 5")
	}
	req.ReviewText = strings.TrimSpace(req.ReviewText)
	if len([]rune(req.ReviewText)) > 1000 {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "review_text must be 1000 characters or fewer")
	}
	if uuid.Validate(c.Params("listing_id")) != nil || (req.RequestID != "" && uuid.Validate(req.RequestID) != nil) {
		return fiber.ErrBadRequest
	}
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(c.Context())
	listingID := c.Params("listing_id")
	var created bool
	reference := ""
	if req.RequestID != "" {
		// A completed booking, as before.
		err = tx.QueryRow(c.Context(), `SELECT listing_id::text FROM provider_requests WHERE id=$1::uuid AND listing_id=$2::uuid AND user_id=$3::uuid AND status='completed' AND NOT EXISTS(SELECT 1 FROM provider_members member WHERE member.provider_id=provider_requests.provider_id AND member.user_id=$3::uuid AND member.is_active=true) FOR UPDATE`, req.RequestID, listingID, userID).Scan(&listingID)
		if err == pgx.ErrNoRows {
			return fiber.NewError(fiber.StatusForbidden, "a completed service request is required before reviewing")
		}
		if err != nil {
			return fiber.ErrInternalServerError
		}
		tag, err := tx.Exec(c.Context(), `INSERT INTO provider_listing_reviews(request_id,listing_id,user_id,rating,review_text,media_urls) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6) ON CONFLICT(request_id) DO NOTHING`, req.RequestID, listingID, userID, req.Rating, req.ReviewText, photos)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		created = tag.RowsAffected() > 0
		if !created {
			tag, err = tx.Exec(c.Context(), `UPDATE provider_listing_reviews SET rating=$4,review_text=$5,media_urls=$6,updated_at=now() WHERE request_id=$1::uuid AND listing_id=$2::uuid AND user_id=$3::uuid`, req.RequestID, listingID, userID, req.Rating, req.ReviewText, photos)
			if err != nil || tag.RowsAffected() == 0 {
				return fiber.ErrForbidden
			}
		}
		reference = "provider-review-" + req.RequestID
	} else {
		// Answered in chat: one review per customer per service, which they can change.
		allowed, checkErr := answeredInChat(c.Context(), tx, userID, listingID, false)
		if checkErr != nil {
			return fiber.ErrInternalServerError
		}
		if !allowed {
			return fiber.NewError(fiber.StatusForbidden, "You can rate this provider after they reply to you in chat")
		}
		if err = tx.QueryRow(c.Context(), `INSERT INTO provider_listing_reviews(listing_id,user_id,rating,review_text,media_urls) VALUES($1::uuid,$2::uuid,$3,$4,$5)
 ON CONFLICT(listing_id,user_id) WHERE request_id IS NULL DO UPDATE SET rating=EXCLUDED.rating,review_text=EXCLUDED.review_text,media_urls=EXCLUDED.media_urls,updated_at=now() RETURNING xmax=0`, listingID, userID, req.Rating, req.ReviewText, photos).Scan(&created); err != nil {
			return fiber.ErrInternalServerError
		}
		reference = "provider-review-chat-" + listingID
	}
	awarded := false
	if created {
		tag, err := tx.Exec(c.Context(), `INSERT INTO xp_transactions(user_id,amount,reason,reference_id) VALUES($1::uuid,$3,'provider_review',$2) ON CONFLICT DO NOTHING`, userID, reference, reviewRewardXP)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		if awarded = tag.RowsAffected() > 0; awarded {
			if err = insertNotification(c.Context(), tx, userID, "", nil, "xp_earned", "Service review reward earned", fmt.Sprintf("You earned %d XP for your first review of this service.", reviewRewardXP)+xpUsage, map[string]any{"xp": reviewRewardXP, "reason": "provider_review"}, "service-review-xp:"+reference); err != nil {
				return fiber.ErrInternalServerError
			}
		}
	}
	if err = tx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	xpAwarded := 0
	if awarded {
		xpAwarded = reviewRewardXP
	}
	return c.JSON(fiber.Map{"rating": req.Rating, "review_text": req.ReviewText, "xp_awarded": xpAwarded})
}

func (m *ProviderMarketplaceController) ReportListing(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	var req struct{ Reason, Details string }
	if err := c.BodyParser(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		return fiber.NewError(fiber.StatusBadRequest, "reason is required")
	}
	_, err := m.db.Exec(c.Context(), `INSERT INTO provider_listing_reports(listing_id,user_id,reason,details) VALUES($1::uuid,$2::uuid,$3,$4)`, c.Params("listing_id"), userID, strings.TrimSpace(req.Reason), strings.TrimSpace(req.Details))
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) ListPlans(c *fiber.Ctx) error {
	rows, err := m.db.Query(c.Context(), `SELECT id::text,code,name,description,amount_ngn,listing_limit,features,flutterwave_plan_id IS NOT NULL,provider_tier_benefits(CASE code WHEN 'provider-monthly' THEN 'bronze' WHEN 'provider-growth' THEN 'silver' WHEN 'provider-business' THEN 'gold' WHEN 'provider-diamond' THEN 'diamond' ELSE '' END) FROM provider_subscription_plans WHERE is_active=true ORDER BY amount_ngn,id`)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []fiber.Map{}
	for rows.Next() {
		var id, code, name, desc string
		var amount float64
		var limit int
		var features, policyJSON []byte
		var cardAvailable bool
		if err := rows.Scan(&id, &code, &name, &desc, &amount, &limit, &features, &cardAvailable, &policyJSON); err != nil {
			return fiber.ErrInternalServerError
		}
		var f map[string]any
		_ = json.Unmarshal(features, &f)
		items = append(items, fiber.Map{"id": id, "code": code, "name": name, "description": desc, "amount_ngn": amount, "listing_limit": limit, "features": f, "entitlements_version": 1, "card_available": cardAvailable, "banktransfer_available": true, "badge_tier": providerPlanTier(code), "badge_label": providerTierLabel(providerPlanTier(code)), "post_policy": mergedPlanPolicy(code, limit, policyJSON), "period_prices": providerPeriodPrices(amount, cardAvailable)})
	}
	return c.JSON(fiber.Map{"items": items, "free_plan": fiber.Map{"code": "provider-free", "name": "Free", "amount_ngn": 0, "listing_limit": 1, "combined_limit": true, "requires_verification": true, "post_policy": mergedPlanPolicy("provider-free", 1, nil)}, "transfer_months": []int{1, 3, 6, 12}})
}

func (m *ProviderMarketplaceController) SubscriptionCheckout(c *fiber.Ctx) error {
	if err := launchCheckoutBlocked(); err != nil {
		return err
	}
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	checkoutTx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer checkoutTx.Rollback(context.Background())
	var locked bool
	if err = checkoutTx.QueryRow(c.Context(), `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, "provider-renewal:"+providerID).Scan(&locked); err != nil {
		return fiber.ErrInternalServerError
	}
	if !locked {
		return fiber.NewError(409, "A renewal change or checkout is already in progress. Check its status before retrying.")
	}
	// Additive migration may not exist in legacy integration fixtures. When it
	// does, the direct gateway respects a reserved Play checkout on this account.
	var playIntentsExist bool
	if err = checkoutTx.QueryRow(c.Context(), `SELECT to_regclass('play_provider_checkout_intents') IS NOT NULL`).Scan(&playIntentsExist); err != nil {
		return fiber.ErrInternalServerError
	}
	if playIntentsExist {
		var reserved bool
		if err = checkoutTx.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM play_provider_checkout_intents WHERE provider_id=$1::uuid AND expires_at>now())`, providerID).Scan(&reserved); err != nil {
			return fiber.ErrInternalServerError
		}
		if reserved {
			return fiber.NewError(409, "A Google Play checkout may still be in progress. Restore purchases before paying again.")
		}
	}
	var alreadySubscribed bool
	if err := checkoutTx.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM provider_subscriptions s WHERE provider_id=$1::uuid AND ((status='active' AND current_period_end>now() AND COALESCE(to_jsonb(s)->>'billing_provider','')<>'free_month') OR (to_jsonb(s)->>'billing_provider'='google_play' AND status IN ('active','pending','grace','past_due'))))`, providerID).Scan(&alreadySubscribed); err != nil {
		return fiber.ErrInternalServerError
	}
	if alreadySubscribed {
		return fiber.NewError(fiber.StatusConflict, "this provider already has an active subscription")
	}
	var uncertain bool
	if err := checkoutTx.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM provider_renewal_preferences WHERE provider_id=$1::uuid AND renewal_status='uncertain')`, providerID).Scan(&uncertain); err != nil {
		return fiber.ErrInternalServerError
	}
	if uncertain {
		return fiber.NewError(409, "Confirm cancellation of the old renewal before starting a new subscription.")
	}
	var req struct {
		PlanID         string `json:"plan_id"`
		PaymentMethod  string `json:"payment_method"`
		RedirectURL    string `json:"redirect_url"`
		DurationMonths int    `json:"duration_months"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	method := strings.ToLower(strings.TrimSpace(req.PaymentMethod))
	if method == "" {
		method = "card"
	}
	if method != "card" && method != "banktransfer" {
		return fiber.NewError(422, "Choose card or bank transfer")
	}
	months := req.DurationMonths
	if months == 0 {
		months = 1
	}
	if months != 1 && months != 3 && months != 6 && months != 12 {
		return fiber.NewError(422, "Choose 1, 3, 6 or 12 months")
	}
	if method == "card" && months != 1 && months != 12 {
		return fiber.NewError(422, "Choose monthly or yearly for card payments; bank transfer also supports 3 or 6 months")
	}
	billingMode := "recurring"
	if method == "banktransfer" || months == 12 {
		billingMode = "one_time"
	}
	var planID, name string
	var amount float64
	var fwPlanID *int64
	err = checkoutTx.QueryRow(c.Context(), `SELECT id::text,name,amount_ngn,flutterwave_plan_id FROM provider_subscription_plans WHERE id=$1::uuid AND is_active=true`, req.PlanID).Scan(&planID, &name, &amount, &fwPlanID)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, "subscription plan not found")
	}
	if err := checkTransportPlan(c.Context(), checkoutTx, providerID, planID, months); err != nil {
		return err
	}
	if method == "card" && months == 1 {
		if fwPlanID == nil {
			return fiber.NewError(fiber.StatusServiceUnavailable, "subscription checkout is not configured for this plan")
		}
		if err := m.validateMonthlyPaymentPlan(c.Context(), *fwPlanID, amount); err != nil {
			return err
		}
	} else {
		fwPlanID = nil
	}
	amount, _ = providerSubscriptionPrice(amount, months)
	var email, fullName, phone, providerName, providerEmail, providerPhone, verificationStatus, countryCode string
	var emailVerified bool
	err = checkoutTx.QueryRow(c.Context(), `SELECT u.email,u.full_name,COALESCE(u.phone,''),u.email_verified,
		p.business_name,p.contact_email,p.contact_phone,p.verification_status,p.country_code
		FROM users u
		JOIN provider_members member ON member.user_id=u.id AND member.provider_id=$2::uuid AND member.is_active=true
		JOIN provider_organizations p ON p.id=member.provider_id AND p.is_active=true
		WHERE u.id=$1::uuid AND u.is_active=true`, userID, providerID).Scan(&email, &fullName, &phone, &emailVerified, &providerName, &providerEmail, &providerPhone, &verificationStatus, &countryCode)
	if err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "complete your provider profile before subscribing")
	}
	if !emailVerified {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "verify your email before subscribing")
	}
	if verificationStatus != "approved" {
		return fiber.NewError(fiber.StatusForbidden, "provider approval is required before subscribing")
	}
	if strings.TrimSpace(providerName) != "" {
		fullName = providerName
	}
	if strings.TrimSpace(providerEmail) != "" {
		email = providerEmail
	}
	if strings.TrimSpace(providerPhone) != "" {
		phone = providerPhone
	}
	if strings.TrimSpace(email) == "" || strings.TrimSpace(fullName) == "" || strings.TrimSpace(phone) == "" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "complete your provider name, email, and phone before subscribing")
	}
	txRef := "PROVIDER-" + uuid.NewString()
	redirect := strings.TrimSpace(req.RedirectURL)
	if redirect == "" {
		redirect = "across://providers/subscription"
	}
	var subscriptionID string
	var pendingCheckout bool
	if err = checkoutTx.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM provider_subscriptions WHERE provider_id=$1::uuid AND status='pending')`, providerID).Scan(&pendingCheckout); err != nil {
		return fiber.ErrInternalServerError
	}
	if pendingCheckout {
		return fiber.NewError(409, "Check your pending payment or cancel its unpaid checkout before choosing another plan.")
	}
	err = checkoutTx.QueryRow(c.Context(), `
		INSERT INTO provider_subscriptions(provider_id,plan_id,status,tx_ref,customer_email,expected_amount_ngn,billing_mode,duration_months,gateway_plan_id)
		VALUES($1::uuid,$2::uuid,'pending',$3,$4,$5,$6,$7,$8)
		RETURNING id::text
	`, providerID, planID, txRef, email, amount, billingMode, months, fwPlanID).Scan(&subscriptionID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if err = checkoutTx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	if err := recordSubscriptionPaymentAttempt(c.Context(), m.db, m.paymentProvider.Name(), subscriptionID, userID, countryCode, amount, "NGN", txRef, method); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "could not record subscription payment")
	}
	checkout, err := m.paymentProvider.InitializeCheckout(c.Context(), paymentCheckoutInput{
		Reference: txRef, Amount: amount, Currency: "NGN", RedirectURL: redirect,
		PaymentMethods: []string{method}, PaymentPlanID: fwPlanID,
		Customer: buildFlutterwaveCustomer(email, fullName, phone),
		Title:    "Atlantic Express Provider Subscription", Description: fmt.Sprintf("%s: %d month(s)", name, months),
		Metadata: map[string]any{
			"payment_kind": "provider_subscription", "provider_id": providerID,
			"billing_mode": billingMode, "duration_months": months, "plan_id": planID, "payment_provider": m.paymentProvider.Name(),
		},
	})
	if err != nil {
		_ = markPaymentInitializationFailed(c.Context(), m.db, m.paymentProvider.Name(), txRef, err)
		var providerErr *paymentProviderError
		if errors.As(err, &providerErr) {
			return fiber.NewError(fiber.StatusBadGateway, providerErr.Message)
		}
		return fiber.NewError(fiber.StatusBadGateway, "payment gateway unavailable")
	}
	if err := markPaymentCheckoutReady(c.Context(), m.db, m.paymentProvider.Name(), txRef, checkout.CheckoutURL); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "could not finalize subscription payment")
	}
	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
		"billing_mode": billingMode, "duration_months": months, "amount_ngn": amount, "payment_method": method, "tx_ref": txRef, "provider": m.paymentProvider.Name(),
		"checkout_link": checkout.CheckoutURL, "redirect_url": redirect,
	})
}

func (m *ProviderMarketplaceController) validateMonthlyPaymentPlan(ctx context.Context, id int64, amountNGN float64) error {
	plan, err := m.paymentProvider.GetPaymentPlan(ctx, id)
	if err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "Flutterwave payment plan could not be verified; checkout is unavailable")
	}
	if !strings.EqualFold(plan.Status, "active") || !strings.EqualFold(plan.Currency, "NGN") || !strings.EqualFold(plan.Interval, "monthly") || math.IsNaN(plan.Amount) || math.IsInf(plan.Amount, 0) || math.Abs(plan.Amount-amountNGN) > 0.005 {
		return fiber.NewError(fiber.StatusConflict, fmt.Sprintf("Flutterwave plan %d is %s %.2f/%s (%s), but the admin plan is NGN %.2f/month; align the plans before checkout", id, plan.Currency, plan.Amount, plan.Interval, plan.Status, amountNGN))
	}
	return nil
}

func settleProviderSubscription(ctx context.Context, db *pgxpool.Pool, txRef, transactionID string, paidAmount float64, currency string) error {
	txRef = strings.TrimSpace(txRef)
	transactionID = strings.TrimSpace(transactionID)
	if txRef == "" || transactionID == "" {
		return fmt.Errorf("provider subscription payment reference is required")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var subscriptionID, providerID, ownerUserID, countryCode, billingMode, existingTransaction string
	var expected float64
	var months int
	err = tx.QueryRow(ctx, `
		SELECT s.id::text,s.provider_id::text,s.expected_amount_ngn,organization.owner_user_id::text,organization.country_code,COALESCE(to_jsonb(s)->>'billing_mode','recurring'),COALESCE(s.flutterwave_transaction_id,''),COALESCE((to_jsonb(s)->>'duration_months')::int,1)
		FROM provider_subscriptions s
		JOIN provider_subscription_plans p ON p.id=s.plan_id
		JOIN provider_organizations organization ON organization.id=s.provider_id
		WHERE s.tx_ref=$1::text AND COALESCE(to_jsonb(s)->>'billing_provider','flutterwave')='flutterwave'
		FOR UPDATE OF s
	`, txRef).Scan(&subscriptionID, &providerID, &expected, &ownerUserID, &countryCode, &billingMode, &existingTransaction, &months)
	if err != nil {
		return fmt.Errorf("provider subscription not found")
	}
	if billingMode == "one_time" && existingTransaction != "" && existingTransaction != transactionID {
		return fmt.Errorf("this prepaid payment has already been confirmed")
	}
	if strings.ToUpper(strings.TrimSpace(currency)) != "NGN" || paidAmount+0.01 < expected {
		return fmt.Errorf("provider subscription amount mismatch")
	}
	if err := settleSubscriptionPaymentLedger(
		ctx, tx, subscriptionID, ownerUserID, countryCode, txRef, transactionID,
		paidAmount, currency, "successful",
	); err != nil {
		return err
	}
	// Serialize settlements per provider so two successful callbacks cannot
	// calculate overlapping entitlement periods.
	var lockedProviderID string
	if err = tx.QueryRow(ctx, `SELECT id::text FROM provider_organizations WHERE id=$1::uuid FOR UPDATE`, providerID).Scan(&lockedProviderID); err != nil {
		return fmt.Errorf("provider subscription owner not found")
	}
	tag, err := tx.Exec(ctx, `INSERT INTO provider_subscription_payments(subscription_id,flutterwave_transaction_id,tx_ref,amount,currency_code) VALUES($1::uuid,$2::text,$3::text,$4::numeric,$5::text) ON CONFLICT(flutterwave_transaction_id) DO NOTHING`, subscriptionID, transactionID, txRef, paidAmount, strings.ToUpper(strings.TrimSpace(currency)))
	if err != nil {
		return err
	}
	isNewPayment := tag.RowsAffected() > 0
	if !isNewPayment {
		var existingSubscriptionID, existingTxRef string
		err = tx.QueryRow(ctx, `SELECT subscription_id::text,tx_ref FROM provider_subscription_payments WHERE flutterwave_transaction_id=$1::text`, transactionID).Scan(&existingSubscriptionID, &existingTxRef)
		if err != nil {
			return err
		}
		if existingSubscriptionID != subscriptionID || existingTxRef != txRef {
			return fmt.Errorf("provider subscription payment reference conflict")
		}
	}
	// A repeated callback must never grant another free month for a transfer.
	if !isNewPayment && billingMode == "one_time" {
		return tx.Commit(ctx)
	}
	var updateTag pgconn.CommandTag
	if isNewPayment {
		updateTag, err = tx.Exec(ctx, `WITH entitlement AS (SELECT GREATEST(now(),COALESCE(MAX(current_period_end) FILTER (WHERE status='active' AND current_period_end>now() AND id<>$1::uuid),now())) AS starts_at FROM provider_subscriptions WHERE provider_id=$3::uuid) UPDATE provider_subscriptions s SET status='active',flutterwave_transaction_id=$2::text,starts_at=entitlement.starts_at,current_period_end=entitlement.starts_at+make_interval(months=>$4::int),last_payment_at=now(),updated_at=now(),version=s.version+1 FROM entitlement WHERE s.id=$1::uuid`, subscriptionID, transactionID, providerID, months)
	} else {
		updateTag, err = tx.Exec(ctx, `UPDATE provider_subscriptions SET status='active',flutterwave_transaction_id=$2::text,starts_at=COALESCE(starts_at,now()),current_period_end=CASE WHEN current_period_end IS NULL OR current_period_end <= now() THEN now()+interval '1 month' ELSE current_period_end END,last_payment_at=COALESCE(last_payment_at,now()),updated_at=now(),version=version+1 WHERE id=$1::uuid AND (status<>'active' OR flutterwave_transaction_id IS NULL OR starts_at IS NULL OR current_period_end IS NULL OR current_period_end <= now())`, subscriptionID, transactionID)
	}
	if err != nil {
		return err
	}
	if isNewPayment || updateTag.RowsAffected() > 0 {
		_, err = tx.Exec(ctx, `INSERT INTO provider_marketplace_events(provider_id,event_type,metadata) VALUES($1::uuid,'subscription_activated',jsonb_build_object('subscription_id',$2::text,'tx_ref',$3::text))`, providerID, subscriptionID, txRef)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (m *ProviderMarketplaceController) AdminListProviders(c *fiber.Ctx) error {
	limit := marketplaceLimit(c)
	cursorTime, cursorID, err := decodeMarketplaceCursor(c.Query("cursor"))
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
	}
	search := strings.TrimSpace(c.Query("search"))
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	rows, err := m.db.Query(c.Context(), `SELECT p.id::text,p.business_name,p.provider_type,p.provider_type_other,p.contact_email,p.contact_phone,p.city,p.state,p.verification_status,p.created_at,COALESCE(s.status,'none'),s.current_period_end FROM provider_organizations p LEFT JOIN LATERAL(SELECT status,current_period_end FROM provider_subscriptions WHERE provider_id=p.id ORDER BY (status='active' AND current_period_end>now()) DESC,COALESCE(to_jsonb(provider_subscriptions)->>'billing_provider','')='free_month',current_period_end DESC NULLS LAST,created_at DESC LIMIT 1)s ON true WHERE ($1='' OR p.verification_status=$1) AND ($2='' OR (p.business_name||' '||p.contact_email||' '||p.contact_phone||' '||p.city||' '||p.state) ILIKE '%'||$2||'%') AND ($3::timestamptz IS NULL OR (p.created_at,p.id)<($3,$4::uuid)) ORDER BY p.created_at DESC,p.id DESC LIMIT $5`, status, search, cursorTime, cursorID, limit+1)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []fiber.Map{}
	var lastCreated time.Time
	var lastID, next string
	for rows.Next() {
		var id, name, providerType, providerTypeOther, email, phone, city, state, status, sub string
		var created time.Time
		var end *time.Time
		if err := rows.Scan(&id, &name, &providerType, &providerTypeOther, &email, &phone, &city, &state, &status, &created, &sub, &end); err != nil {
			return fiber.ErrInternalServerError
		}
		if len(items) == limit {
			next = encodeMarketplaceCursor(lastCreated, lastID)
			break
		}
		items = append(items, fiber.Map{"id": id, "business_name": name, "provider_type": providerType, "provider_type_other": providerTypeOther, "contact_email": email, "contact_phone": phone, "city": city, "state": state, "verification_status": status, "created_at": created, "subscription_status": sub, "subscription_ends_at": end})
		lastCreated, lastID = created, id
	}
	if err := rows.Err(); err != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	return providerIdentityJSON(c, m.db, fiber.Map{"items": items, "next_cursor": next, "has_more": next != ""}, m.s3)
}

func (m *ProviderMarketplaceController) AdminVerifyProvider(c *fiber.Ctx) error {
	adminID, _ := c.Locals("admin_id").(string)
	var req struct{ Status, Notes string }
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "approved" && status != "rejected" && status != "suspended" {
		return fiber.NewError(fiber.StatusBadRequest, "invalid verification status")
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_organizations SET verification_status=$2,verification_notes=$3,verified_at=CASE WHEN $2='approved' THEN now() ELSE verified_at END,verified_by=$4::uuid,updated_at=now() WHERE id=$1::uuid AND ($2<>'approved' OR EXISTS(SELECT 1 FROM (SELECT DISTINCT ON (d.document_type) d.document_type,d.status,d.expires_on FROM provider_verification_documents d WHERE d.provider_id=provider_organizations.id AND d.document_type IN ('government_id','drivers_license') ORDER BY d.document_type,d.created_at DESC,d.id DESC) latest WHERE latest.status='approved' AND ((SELECT count(*)=3 FROM driver_required_documents(provider_organizations.id)) OR ((latest.expires_on IS NULL OR latest.expires_on>=CURRENT_DATE) AND (latest.document_type<>'drivers_license' OR latest.expires_on IS NOT NULL)))))`, c.Params("provider_id"), status, strings.TrimSpace(req.Notes), adminID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		if status == "approved" {
			return fiber.NewError(fiber.StatusConflict, "Approve a current government-issued ID or driver licence before approving the provider. Driver/rider approval also requires the five transport documents.")
		}
		return fiber.ErrNotFound
	}
	message := "Your Atlantic Express provider verification is now " + status + "."
	if strings.TrimSpace(req.Notes) != "" {
		message += " " + strings.TrimSpace(req.Notes)
	}
	m.queueProviderActivity(c.Context(), c.Params("provider_id"), "", "provider_"+status, "Provider verification updated", message, "provider-verification:"+c.Params("provider_id")+":"+status, map[string]any{"status": status, "notes": strings.TrimSpace(req.Notes)})
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) AdminListListings(c *fiber.Ctx) error {
	return m.listListings(c, "admin", "")
}

func (m *ProviderMarketplaceController) AdminModerateListing(c *fiber.Ctx) error {
	adminID, _ := c.Locals("admin_id").(string)
	var req struct {
		Status                  string `json:"status"`
		Notes                   string `json:"notes"`
		ExpectedContentRevision *int64 `json:"expected_content_revision"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "approved" && status != "rejected" && status != "suspended" {
		return fiber.NewError(fiber.StatusBadRequest, "invalid moderation status")
	}
	if status == "approved" {
		var owner string
		if err := m.db.QueryRow(c.Context(), `SELECT provider_id::text FROM provider_listings WHERE id=$1::uuid`, c.Params("listing_id")).Scan(&owner); err != nil {
			return fiber.ErrNotFound
		}
		if err := m.requirePublishingEligibility(c.Context(), owner); err != nil {
			return err
		}
	}
	var providerID, title, persistedStatus string
	var updatedAt time.Time
	err := m.db.QueryRow(c.Context(), `UPDATE provider_listings SET status=$2,moderation_notes=$3,moderated_by=$4::uuid,moderated_at=now(),published_at=CASE WHEN $2='approved' THEN COALESCE(published_at,now()) ELSE published_at END,updated_at=now() WHERE id=$1::uuid AND status<>'archived' AND ($2<>'approved' OR EXISTS(SELECT 1 FROM provider_public_identity identity WHERE identity.provider_id=provider_listings.provider_id AND identity.verified AND ($6::boolean OR identity.paid_active))) AND ($5::bigint IS NULL OR COALESCE((to_jsonb(provider_listings)->>'content_revision')::bigint,0)=$5) RETURNING provider_id::text,title,status::text,updated_at`, c.Params("listing_id"), status, strings.TrimSpace(req.Notes), adminID, req.ExpectedContentRevision, !m.subscriptionsRequired()).Scan(&providerID, &title, &persistedStatus, &updatedAt)
	if err == pgx.ErrNoRows {
		var exists bool
		if e := m.db.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM provider_listings WHERE id=$1::uuid AND status<>'archived')`, c.Params("listing_id")).Scan(&exists); e == nil && exists {
			return fiber.NewError(fiber.StatusConflict, "This listing changed after you opened it. Reload listings and review the latest changes before approving.")
		}
		return fiber.ErrNotFound
	}
	if err != nil {
		if capacityErr := providerCapacityError(err); capacityErr != nil {
			return capacityErr
		}
		return fiber.ErrInternalServerError
	}
	message := title + " was " + persistedStatus + " by Atlantic Express."
	if strings.TrimSpace(req.Notes) != "" {
		message += " " + strings.TrimSpace(req.Notes)
	}
	m.queueProviderActivity(c.Context(), providerID, c.Params("listing_id"), "listing_"+persistedStatus, "Service listing updated", message, "listing-moderation:"+c.Params("listing_id")+":"+persistedStatus, map[string]any{"status": persistedStatus, "notes": strings.TrimSpace(req.Notes), "listing_title": title})
	return c.JSON(fiber.Map{"id": c.Params("listing_id"), "title": title, "status": persistedStatus, "updated_at": updatedAt})
}

func (m *ProviderMarketplaceController) AdminProviderSubscriptionAccess(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"free_plan": true, "listing_limit": 1, "combined_limit": true, "launch_access_active": traffic.Now().Launch.Active, "launch_ends_at": traffic.Now().Launch.EndsAt, "source": "permanent_free_tier"})
}

func (m *ProviderMarketplaceController) validateActiveProviderPlans(ctx context.Context) error {
	var available bool
	if err := m.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM provider_subscription_plans WHERE is_active=TRUE AND amount_ngn>0)`).Scan(&available); err != nil {
		return fiber.ErrInternalServerError
	}
	if !available {
		return fiber.NewError(fiber.StatusConflict, "create an active monthly subscription plan before enabling paid access")
	}
	return nil
}

func (m *ProviderMarketplaceController) AdminSetProviderSubscriptionAccess(c *fiber.Ctx) error {
	return fiber.NewError(410, "The temporary free launch period has been replaced by the permanent one-listing Free tier.")
}

func (m *ProviderMarketplaceController) AdminUpsertPlan(c *fiber.Ctx) error {
	var req struct {
		Code              string         `json:"code"`
		Name              string         `json:"name"`
		Description       string         `json:"description"`
		AmountNGN         float64        `json:"amount_ngn"`
		ListingLimit      int            `json:"listing_limit"`
		FlutterwavePlanID *int64         `json:"flutterwave_plan_id"`
		Features          map[string]any `json:"features"`
		IsActive          *bool          `json:"is_active"`
	}
	if err := c.BodyParser(&req); err != nil {
		return fiber.ErrBadRequest
	}
	if strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.Name) == "" || req.AmountNGN <= 0 || math.IsNaN(req.AmountNGN) || math.IsInf(req.AmountNGN, 0) {
		return fiber.NewError(fiber.StatusBadRequest, "code, name, and a positive amount_ngn are required")
	}
	if req.FlutterwavePlanID != nil && (req.IsActive == nil || *req.IsActive) {
		if err := m.validateMonthlyPaymentPlan(c.Context(), *req.FlutterwavePlanID, req.AmountNGN); err != nil {
			return err
		}
	}
	if req.ListingLimit < 1 {
		req.ListingLimit = 20
	}
	features, _ := json.Marshal(req.Features)
	active := true
	if req.IsActive != nil {
		active = *req.IsActive
	}
	var id string
	err := m.db.QueryRow(c.Context(), `INSERT INTO provider_subscription_plans(code,name,description,amount_ngn,listing_limit,flutterwave_plan_id,features,is_active) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8) ON CONFLICT(code) DO UPDATE SET name=EXCLUDED.name,description=EXCLUDED.description,listing_limit=EXCLUDED.listing_limit,features=EXCLUDED.features,is_active=EXCLUDED.is_active,updated_at=now() WHERE provider_subscription_plans.amount_ngn=EXCLUDED.amount_ngn AND provider_subscription_plans.flutterwave_plan_id IS NOT DISTINCT FROM EXCLUDED.flutterwave_plan_id RETURNING id::text`, marketplaceSlug(req.Code), strings.TrimSpace(req.Name), strings.TrimSpace(req.Description), req.AmountNGN, req.ListingLimit, req.FlutterwavePlanID, features, active).Scan(&id)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusConflict, "use the plan price control to change an existing plan's price or Flutterwave link")
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"id": id})
}

func (m *ProviderMarketplaceController) AdminChangePlanPrice(c *fiber.Ctx) error {
	var req struct {
		AmountNGN         *int64 `json:"amount_ngn"`
		FlutterwavePlanID *int64 `json:"flutterwave_plan_id"`
	}
	if err := c.BodyParser(&req); err != nil || req.AmountNGN == nil || *req.AmountNGN < 1 || *req.AmountNGN > 100000000 {
		return fiber.NewError(fiber.StatusBadRequest, "amount_ngn must be a positive whole-naira amount")
	}
	var name string
	var oldAmount float64
	var oldGatewayID *int64
	err := m.db.QueryRow(c.Context(), `SELECT name,amount_ngn,flutterwave_plan_id FROM provider_subscription_plans WHERE id=$1::uuid AND is_active=TRUE`, c.Params("plan_id")).Scan(&name, &oldAmount, &oldGatewayID)
	if err == pgx.ErrNoRows {
		return fiber.ErrNotFound
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	newGatewayID := int64(0)
	if req.FlutterwavePlanID != nil {
		if *req.FlutterwavePlanID < 1 {
			return fiber.NewError(fiber.StatusBadRequest, "flutterwave_plan_id must be positive")
		}
		if err := m.validateMonthlyPaymentPlan(c.Context(), *req.FlutterwavePlanID, float64(*req.AmountNGN)); err != nil {
			return err
		}
		newGatewayID = *req.FlutterwavePlanID
	} else if oldGatewayID != nil {
		gatewayPlan, err := m.paymentProvider.GetPaymentPlan(c.Context(), *oldGatewayID)
		if err != nil {
			return fiber.NewError(fiber.StatusBadGateway, "the linked Flutterwave plan could not be verified")
		}
		if strings.EqualFold(gatewayPlan.Status, "active") && strings.EqualFold(gatewayPlan.Currency, "NGN") && strings.EqualFold(gatewayPlan.Interval, "monthly") && math.Abs(gatewayPlan.Amount-float64(*req.AmountNGN)) <= 0.005 {
			newGatewayID = *oldGatewayID
		}
	}
	if newGatewayID == 0 {
		created, err := m.paymentProvider.CreateMonthlyPaymentPlan(c.Context(), name, *req.AmountNGN)
		if err != nil {
			return fiber.NewError(fiber.StatusBadGateway, "Flutterwave could not create the new monthly plan")
		}
		newGatewayID = created.ID
		if err := m.validateMonthlyPaymentPlan(c.Context(), newGatewayID, float64(*req.AmountNGN)); err != nil {
			return err
		}
	}
	adminID, _ := c.Locals("admin_id").(string)
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	tag, err := tx.Exec(c.Context(), `UPDATE provider_subscription_plans SET amount_ngn=$2,flutterwave_plan_id=$3,updated_at=now()
		WHERE id=$1::uuid AND is_active=TRUE AND amount_ngn=$4 AND flutterwave_plan_id IS NOT DISTINCT FROM $5`, c.Params("plan_id"), *req.AmountNGN, newGatewayID, oldAmount, oldGatewayID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusConflict, "plan changed during price update; refresh and retry")
	}
	if _, err := tx.Exec(c.Context(), `INSERT INTO provider_subscription_plan_price_events(plan_id,admin_id,old_amount_ngn,new_amount_ngn,old_flutterwave_plan_id,new_flutterwave_plan_id)
		VALUES($1::uuid,$2::uuid,$3,$4,$5,$6)`, c.Params("plan_id"), adminID, oldAmount, *req.AmountNGN, oldGatewayID, newGatewayID); err != nil {
		return fiber.ErrInternalServerError
	}
	if err := tx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	m.gatewayMu.Lock()
	m.gatewayExpiry = time.Time{}
	m.gatewayMu.Unlock()
	return c.JSON(fiber.Map{"id": c.Params("plan_id"), "amount_ngn": *req.AmountNGN, "flutterwave_plan_id": newGatewayID, "existing_subscriptions_unchanged": true})
}

func (m *ProviderMarketplaceController) activeProviderGatewaySubscriptions(ctx context.Context, fresh bool) ([]gatewaySubscription, error) {
	m.gatewayMu.Lock()
	defer m.gatewayMu.Unlock()
	if !fresh && time.Now().Before(m.gatewayExpiry) {
		return append([]gatewaySubscription(nil), m.gatewayItems...), nil
	}
	rows, err := m.db.Query(ctx, `SELECT DISTINCT plan_id FROM (
		SELECT flutterwave_plan_id AS plan_id FROM provider_subscription_plans WHERE flutterwave_plan_id IS NOT NULL
		UNION ALL SELECT old_flutterwave_plan_id FROM provider_subscription_plan_price_events WHERE old_flutterwave_plan_id IS NOT NULL
	) linked ORDER BY plan_id`)
	if err != nil {
		return nil, err
	}
	planIDs := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		planIDs = append(planIDs, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	items := []gatewaySubscription{}
	for _, id := range planIDs {
		found, err := m.paymentProvider.ListActiveSubscriptions(ctx, id)
		if err != nil {
			return nil, err
		}
		items = append(items, found...)
	}
	m.gatewayItems = append([]gatewaySubscription(nil), items...)
	m.gatewayExpiry = time.Now().Add(30 * time.Second)
	return items, nil
}

func (m *ProviderMarketplaceController) AdminListGatewaySubscriptions(c *fiber.Ctx) error {
	items, err := m.activeProviderGatewaySubscriptions(c.Context(), c.Query("refresh") == "true")
	if err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "active Flutterwave subscriptions could not be checked")
	}
	results := make([]fiber.Map, 0, len(items))
	for _, item := range items {
		results = append(results, fiber.Map{"id": item.ID, "plan_id": item.PlanID, "amount_ngn": item.Amount, "customer_email": item.Customer.Email, "status": item.Status})
	}
	return c.JSON(fiber.Map{"items": results})
}

func (m *ProviderMarketplaceController) AdminCancelGatewaySubscription(c *fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("subscription_id"), 10, 64)
	if err != nil || id <= 0 {
		return fiber.ErrBadRequest
	}
	items, err := m.activeProviderGatewaySubscriptions(c.Context(), true)
	if err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "active Flutterwave subscriptions could not be checked")
	}
	var target *gatewaySubscription
	for _, item := range items {
		if item.ID == id {
			copy := item
			target = &copy
			break
		}
	}
	if target == nil {
		return fiber.NewError(fiber.StatusConflict, "this subscription is no longer active on a linked provider plan")
	}
	adminID, _ := c.Locals("admin_id").(string)
	var inserted int64
	err = m.db.QueryRow(c.Context(), `INSERT INTO provider_gateway_subscription_cancellations(subscription_id,plan_id,admin_id,status)
		VALUES($1,$2,$3::uuid,'pending') ON CONFLICT(subscription_id) DO NOTHING RETURNING subscription_id`, id, target.PlanID, adminID).Scan(&inserted)
	if err == pgx.ErrNoRows {
		err = m.db.QueryRow(c.Context(), `UPDATE provider_gateway_subscription_cancellations SET status='pending',admin_id=$3::uuid,updated_at=now()
			WHERE subscription_id=$1 AND plan_id=$2 AND status='uncertain' AND updated_at<now()-interval '1 minute'
			RETURNING subscription_id`, id, target.PlanID, adminID).Scan(&inserted)
		if err == pgx.ErrNoRows {
			return fiber.NewError(fiber.StatusConflict, "a cancellation is already in progress; refresh Flutterwave status before retrying")
		}
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	status := "uncertain"
	defer func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, updateErr := m.db.Exec(updateCtx, `UPDATE provider_gateway_subscription_cancellations SET status=$2,updated_at=now() WHERE subscription_id=$1`, id, status); updateErr != nil {
			log.Printf("could not record Flutterwave cancellation status subscription_id=%d status=%s: %v", id, status, updateErr)
		}
	}()
	if err := m.paymentProvider.CancelSubscription(c.Context(), id); err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "Flutterwave did not confirm cancellation; check its dashboard")
	}
	remaining, err := m.paymentProvider.ListActiveSubscriptions(c.Context(), target.PlanID)
	if err != nil {
		return fiber.NewError(fiber.StatusBadGateway, "cancellation was sent but gateway status could not be verified")
	}
	for _, item := range remaining {
		if item.ID == id {
			return fiber.NewError(fiber.StatusBadGateway, "Flutterwave still reports this subscription active")
		}
	}
	status = "confirmed"
	m.gatewayMu.Lock()
	m.gatewayExpiry = time.Time{}
	m.gatewayMu.Unlock()
	return c.JSON(fiber.Map{"id": id, "status": "cancelled", "plan_id": target.PlanID})
}

func (m *ProviderMarketplaceController) AdminListPlans(c *fiber.Ctx) error {
	rows, err := m.db.Query(c.Context(), `SELECT id::text,code,name,description,amount_ngn,billing_interval,listing_limit,flutterwave_plan_id,is_active,created_at,updated_at,provider_tier_benefits(CASE code WHEN 'provider-monthly' THEN 'bronze' WHEN 'provider-growth' THEN 'silver' WHEN 'provider-business' THEN 'gold' WHEN 'provider-diamond' THEN 'diamond' ELSE '' END) FROM provider_subscription_plans ORDER BY is_active DESC,amount_ngn,id`)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []fiber.Map{}
	for rows.Next() {
		var id, code, name, description, interval string
		var amount float64
		var listingLimit int
		var flutterwavePlanID *int64
		var active bool
		var createdAt, updatedAt time.Time
		var policyJSON []byte
		if err := rows.Scan(&id, &code, &name, &description, &amount, &interval, &listingLimit, &flutterwavePlanID, &active, &createdAt, &updatedAt, &policyJSON); err != nil {
			return fiber.ErrInternalServerError
		}
		yearly, savings := providerSubscriptionPrice(amount, 12)
		items = append(items, fiber.Map{"id": id, "code": code, "name": name, "description": description, "amount_ngn": amount, "yearly_amount_ngn": yearly, "yearly_savings_ngn": savings, "yearly_discount_percent": providerYearlyDiscountPercent, "billing_interval": interval, "listing_limit": listingLimit, "post_policy": mergedPlanPolicy(code, listingLimit, policyJSON), "badge_tier": providerPlanTier(code), "flutterwave_plan_id": flutterwavePlanID, "is_active": active, "created_at": createdAt, "updated_at": updatedAt})
	}
	if err := rows.Err(); err != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	if c.Query("verify") != "true" {
		return c.JSON(fiber.Map{"items": items, "gateway_verification": "not_requested"})
	}
	for _, item := range items {
		item["gateway_price_matches"] = false
		gatewayID, _ := item["flutterwave_plan_id"].(*int64)
		// A typed nil pointer stored in an interface is not equal to nil.
		// Transfer-only plans intentionally have no recurring gateway ID.
		if !item["is_active"].(bool) || gatewayID == nil {
			continue
		}
		gateway, err := m.paymentProvider.GetPaymentPlan(c.Context(), *gatewayID)
		if err != nil {
			item["gateway_plan_status"] = "unavailable"
			continue
		}
		item["gateway_plan_amount_ngn"] = gateway.Amount
		item["gateway_plan_status"] = gateway.Status
		item["gateway_price_matches"] = strings.EqualFold(gateway.Status, "active") && strings.EqualFold(gateway.Currency, "NGN") && strings.EqualFold(gateway.Interval, "monthly") && math.Abs(gateway.Amount-item["amount_ngn"].(float64)) <= 0.005
	}
	return c.JSON(fiber.Map{"items": items})
}

// AdminDeactivatePlan removes a plan from sale without deleting financial history
// or revoking access already paid for by existing subscribers.
func (m *ProviderMarketplaceController) AdminDeactivatePlan(c *fiber.Ctx) error {
	tag, err := m.db.Exec(c.Context(), `UPDATE provider_subscription_plans SET is_active=false,updated_at=now() WHERE id=$1::uuid AND is_active=true`, c.Params("plan_id"))
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.ErrNotFound
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func parseNumericID(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	default:
		return fmt.Sprint(v)
	}
}
