package controllers

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type merchantProductPayload struct {
	PaymentMode          string                `json:"payment_mode"`
	Title                string                `json:"title"`
	Description          string                `json:"description"`
	CategoryPath         []string              `json:"category_path"`
	VideoURLs            []string              `json:"video_urls"`
	ImageURLs            []string              `json:"image_urls"`
	Price                float64               `json:"local_selling_price"`
	CurrencyCode         string                `json:"currency_code"`
	CompareAtPrice       *float64              `json:"compare_at_price"`
	FlashSalePrice       *float64              `json:"flash_sale_price"`
	IsFlashSale          bool                  `json:"is_flash_sale"`
	InventoryCount       int                   `json:"inventory_count"`
	MerchantSKU          string                `json:"sku"`
	FulfillmentMode      string                `json:"fulfillment_mode"`
	InventoryCountryCode string                `json:"inventory_country_code"`
	InventoryCity        string                `json:"inventory_city"`
	InventoryLocation    string                `json:"inventory_location"`
	InventoryLatitude    *float64              `json:"inventory_latitude"`
	InventoryLongitude   *float64              `json:"inventory_longitude"`
	StockState           string                `json:"stock_state"`
	HandlingTimeHours    int                   `json:"handling_time_hours"`
	DeliveryMinDays      int                   `json:"delivery_min_days"`
	DeliveryMaxDays      int                   `json:"delivery_max_days"`
	DeliveryMethods      []string              `json:"delivery_methods"`
	DeliveryAreas        []productDeliveryArea `json:"delivery_areas"`
	ReturnPolicy         string                `json:"return_policy"`
	AtlanticLastMile     bool                  `json:"atlantic_last_mile"`
	// Optional buyer-facing details. nil (older apps) keeps what is saved.
	Details *productDetails `json:"details"`
}

// productDetails gives buyers the full picture: condition, brand and the
// colours or sizes the seller can supply. Stored in factory_details.details.
type productDetails struct {
	Condition string   `json:"condition"`
	Brand     string   `json:"brand"`
	Colors    []string `json:"colors"`
	Sizes     []string `json:"sizes"`
}

func normalizeProductDetails(d *productDetails) error {
	if d == nil {
		return nil
	}
	d.Condition = strings.ToLower(strings.TrimSpace(d.Condition))
	switch d.Condition {
	case "", "new", "used", "refurbished":
	default:
		return fmt.Errorf("condition must be new, used or refurbished")
	}
	d.Brand = strings.TrimSpace(d.Brand)
	if len([]rune(d.Brand)) > 80 {
		return fmt.Errorf("brand can be at most 80 characters")
	}
	clean := func(values []string, label string) ([]string, error) {
		out, seen := []string{}, map[string]bool{}
		for _, value := range values {
			value = strings.TrimSpace(value)
			key := strings.ToLower(value)
			if value == "" || seen[key] {
				continue
			}
			if len([]rune(value)) > 40 {
				return nil, fmt.Errorf("each %s can be at most 40 characters", label)
			}
			seen[key] = true
			out = append(out, value)
		}
		if len(out) > 20 {
			return nil, fmt.Errorf("add at most 20 %ss", label)
		}
		return out, nil
	}
	var err error
	if d.Colors, err = clean(d.Colors, "colour"); err != nil {
		return err
	}
	d.Sizes, err = clean(d.Sizes, "size")
	return err
}

func productDetailsJSON(d *productDetails) any {
	if d == nil {
		return nil
	}
	raw, _ := json.Marshal(d)
	return string(raw)
}

func normalizeMerchantProduct(req *merchantProductPayload) {
	if req.VideoURLs == nil {
		req.VideoURLs = []string{}
	}
	// Marketplace sellers always retain fulfilment responsibility. Ignore the
	// retired Atlantic last-mile flag from older cached portal builds.
	req.AtlanticLastMile = false
	req.PaymentMode = "contact"
	req.FulfillmentMode = strings.ToLower(strings.TrimSpace(req.FulfillmentMode))
	if req.FulfillmentMode == "" {
		req.FulfillmentMode = "merchant_local"
	}
	req.InventoryCountryCode = strings.ToUpper(strings.TrimSpace(req.InventoryCountryCode))
	req.CurrencyCode = strings.ToUpper(strings.TrimSpace(req.CurrencyCode))
	if req.CurrencyCode == "" {
		req.CurrencyCode = "NGN"
	}
	if req.InventoryCountryCode == "" {
		req.InventoryCountryCode = "NG"
	}
	req.InventoryCity = strings.TrimSpace(req.InventoryCity)
	req.InventoryLocation = strings.TrimSpace(req.InventoryLocation)
	req.StockState = strings.ToLower(strings.TrimSpace(req.StockState))
	// Normalize values emitted by older cached versions of the provider portal.
	// The fulfillment route is authoritative; stock_state is stored canonically.
	switch req.FulfillmentMode {
	case "merchant_local":
		switch req.StockState {
		case "", "available", "in_stock", "locally_available":
			req.StockState = "locally_available"
		}
		if req.InventoryCountryCode == "" {
			req.InventoryCountryCode = "NG"
		}
	case "merchant_cross_border":
		req.InventoryLatitude = nil
		req.InventoryLongitude = nil
		switch req.StockState {
		case "", "available", "in_stock", "foreign_stock":
			req.StockState = "foreign_stock"
		case "preorder", "made_to_order", "import_on_demand":
			req.StockState = "import_on_demand"
		}
	}
	if req.HandlingTimeHours == 0 {
		req.HandlingTimeHours = 24
	}
	if req.DeliveryMinDays == 0 {
		req.DeliveryMinDays = 1
	}
	if req.DeliveryMaxDays == 0 {
		if req.FulfillmentMode == "merchant_cross_border" {
			req.DeliveryMaxDays = 30
		} else {
			req.DeliveryMaxDays = 7
		}
	}
	if len(req.DeliveryMethods) == 0 {
		req.DeliveryMethods = []string{"delivery"}
	}
	for i := range req.DeliveryMethods {
		req.DeliveryMethods[i] = strings.ToLower(strings.TrimSpace(req.DeliveryMethods[i]))
	}
	req.ReturnPolicy = strings.TrimSpace(req.ReturnPolicy)
}

func validateMerchantProduct(req merchantProductPayload) error {
	if req.PaymentMode != "" && req.PaymentMode != "flutterwave" && req.PaymentMode != "contact" && req.PaymentMode != "both" {
		return fmt.Errorf("choose Flutterwave checkout, contact me, or both")
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Description) == "" {
		return fmt.Errorf("title and description are required")
	}
	if err := normalizeProductDetails(req.Details); err != nil {
		return err
	}
	if req.Price <= 0 || req.InventoryCount < 0 {
		return fmt.Errorf("price must be positive and inventory cannot be negative")
	}
	if !deliveryCurrencyCode.MatchString(req.CurrencyCode) {
		return fmt.Errorf("a three-letter price currency is required")
	}
	if len(req.ImageURLs) == 0 || len(req.ImageURLs) > 20 {
		return fmt.Errorf("between 1 and 20 product images are required")
	}
	for _, u := range req.ImageURLs {
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "/api/v1/public/images/view/") {
			return fmt.Errorf("product images must use approved HTTPS storage")
		}
	}
	if req.CompareAtPrice != nil && *req.CompareAtPrice > 0 && *req.CompareAtPrice <= req.Price {
		return fmt.Errorf("crossed-out price must be greater than the selling price")
	}
	if req.IsFlashSale && (req.FlashSalePrice == nil || *req.FlashSalePrice <= 0 || *req.FlashSalePrice >= req.Price) {
		return fmt.Errorf("flash sale price must be lower than the selling price")
	}
	if req.FulfillmentMode != "merchant_local" && req.FulfillmentMode != "merchant_cross_border" {
		return fmt.Errorf("fulfilment mode must be merchant_local or merchant_cross_border")
	}
	if len(req.InventoryCountryCode) != 2 || req.InventoryCity == "" || req.InventoryLocation == "" {
		return fmt.Errorf("inventory country, city, and location are required")
	}
	if (req.InventoryLatitude == nil) != (req.InventoryLongitude == nil) {
		return fmt.Errorf("inventory latitude and longitude must be supplied together")
	}
	if req.InventoryLatitude != nil && (*req.InventoryLatitude < -90 || *req.InventoryLatitude > 90 || *req.InventoryLongitude < -180 || *req.InventoryLongitude > 180) {
		return fmt.Errorf("invalid inventory coordinates")
	}
	if req.FulfillmentMode == "merchant_local" && req.InventoryLatitude == nil {
		return fmt.Errorf("capture the local stock location so nearby customers can discover this product")
	}
	if req.FulfillmentMode == "merchant_local" && req.StockState != "locally_available" {
		return fmt.Errorf("local products must already be available in the stated stock country")
	}
	if req.FulfillmentMode == "merchant_cross_border" {
		if req.StockState != "foreign_stock" && req.StockState != "import_on_demand" {
			return fmt.Errorf("cross-border products must use foreign_stock or import_on_demand")
		}
	}
	if _, err := normalizeProductDeliveryAreas(req.DeliveryAreas, req.InventoryCountryCode, req.FulfillmentMode, req.CurrencyCode, req.Price); err != nil {
		return err
	}
	if req.HandlingTimeHours < 0 || req.DeliveryMinDays < 0 || req.DeliveryMaxDays < req.DeliveryMinDays {
		return fmt.Errorf("delivery window is invalid")
	}
	allowedMethods := map[string]bool{"delivery": true, "pickup": true}
	for _, method := range req.DeliveryMethods {
		if !allowedMethods[method] {
			return fmt.Errorf("unsupported delivery method: %s", method)
		}
	}
	return nil
}

func (m *ProviderMarketplaceController) CreateMerchantProduct(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.NewError(fiber.StatusForbidden, "provider access required")
	}
	canSellProducts, _, err := m.providerCapabilities(c.Context(), providerID)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	if !canSellProducts {
		return fiber.NewError(fiber.StatusForbidden, "this provider profile is registered for services, not products")
	}
	listingLimit, err := m.providerListingLimit(c.Context(), providerID)
	if err == pgx.ErrNoRows {
		return fiber.NewError(fiber.StatusPaymentRequired, "an active provider subscription is required")
	} else if err != nil {
		return fiber.ErrInternalServerError
	}
	var productCount int
	if err = m.db.QueryRow(c.Context(), `SELECT (SELECT count(*) FROM products WHERE provider_id=$1::uuid AND moderation_status<>'archived')+(SELECT count(*) FROM provider_listings WHERE provider_id=$1::uuid AND status<>'archived')`, providerID).Scan(&productCount); err != nil {
		return fiber.ErrInternalServerError
	}
	if productCount >= listingLimit {
		return fiber.NewError(fiber.StatusPaymentRequired, "your current subscription product limit has been reached")
	}
	var req merchantProductPayload
	if c.BodyParser(&req) != nil {
		return fiber.ErrBadRequest
	}
	normalizeMerchantProduct(&req)
	req.DeliveryAreas, err = normalizeProductDeliveryAreas(req.DeliveryAreas, req.InventoryCountryCode, req.FulfillmentMode, req.CurrencyCode, req.Price)
	if err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	if err = validateMerchantProduct(req); err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	if err = validateEnabledDeliveryMarkets(c.Context(), m.db, req.DeliveryAreas); err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	sku := strings.ToUpper(strings.TrimSpace(req.MerchantSKU))
	if sku == "" {
		sku = "MER-" + strings.ToUpper(strings.ReplaceAll(uuid.NewString()[:12], "-", ""))
	}
	id := uuid.New()
	factoryFields := map[string]any{"video_urls": req.VideoURLs, "merchant_managed": true, "inventory_country_code": req.InventoryCountryCode, "inventory_city": req.InventoryCity}
	if req.Details != nil {
		factoryFields["details"] = req.Details
	}
	factory, _ := json.Marshal(factoryFields)
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	err = tx.QueryRow(c.Context(), `INSERT INTO products(id,provider_id,fulfillment_mode,moderation_status,sku,title,description,category_path,variants,image_urls,cost_price_rmb,local_selling_price,compare_at_price,exchange_rate_snapshot,inventory_count,factory_details,is_active,is_flash_sale,flash_sale_price,inventory_country_code,inventory_city,inventory_location,stock_state,handling_time_hours,delivery_min_days,delivery_max_days,delivery_methods,return_policy,atlantic_last_mile,inventory_latitude,inventory_longitude,local_currency_code,payment_mode) VALUES($1,$2::uuid,$3,'draft',$4,$5,$6,$7,'[]'::jsonb,$8,0,$9,$10,1,$11,$12::jsonb,false,$13,CASE WHEN $13 THEN $14::numeric ELSE NULL END,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,COALESCE(NULLIF($28,''),'flutterwave')) RETURNING id`, id, providerID, req.FulfillmentMode, sku, strings.TrimSpace(req.Title), strings.TrimSpace(req.Description), req.CategoryPath, req.ImageURLs, req.Price, req.CompareAtPrice, req.InventoryCount, factory, req.IsFlashSale, req.FlashSalePrice, req.InventoryCountryCode, req.InventoryCity, req.InventoryLocation, req.StockState, req.HandlingTimeHours, req.DeliveryMinDays, req.DeliveryMaxDays, req.DeliveryMethods, req.ReturnPolicy, req.AtlanticLastMile, req.InventoryLatitude, req.InventoryLongitude, req.CurrencyCode, req.PaymentMode).Scan(&id)
	if err != nil {
		if capacityErr := providerCapacityError(err); capacityErr != nil {
			return capacityErr
		}
		return fiber.NewError(fiber.StatusConflict, "could not create product; check that the SKU is unique")
	}
	if err := replaceProductDeliveryAreas(c.Context(), tx, id.String(), req.DeliveryAreas); err != nil {
		return fiber.ErrInternalServerError
	}
	if err := tx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	return c.Status(fiber.StatusCreated).JSON(fiber.Map{"id": id, "sku": sku, "status": "draft"})
}

func (m *ProviderMarketplaceController) UpdateMerchantProduct(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	var req merchantProductPayload
	if c.BodyParser(&req) != nil {
		return fiber.ErrBadRequest
	}
	normalizeMerchantProduct(&req)
	if err = validateMerchantProduct(req); err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	tx, err := m.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer tx.Rollback(c.Context())
	var previousAreasJSON []byte
	err = tx.QueryRow(c.Context(), `SELECT COALESCE((SELECT jsonb_agg(jsonb_build_object(
	  'country_code',a.country_code,'state',a.state_key,'city',a.city_key,
	  'item_price',a.delivered_price-a.delivery_fee,'currency_code',a.currency_code,
	  'uses_primary_price',COALESCE((to_jsonb(a)->>'uses_primary_price')::boolean,false))) FROM product_delivery_areas a WHERE a.product_id=p.id),'[]'::jsonb)
	  FROM products p WHERE p.id=$1::uuid AND p.provider_id=$2::uuid AND p.moderation_status<>'archived' FOR UPDATE`, c.Params("product_id"), providerID).Scan(&previousAreasJSON)
	if err == pgx.ErrNoRows {
		return fiber.ErrNotFound
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	var previousAreas []productDeliveryArea
	if json.Unmarshal(previousAreasJSON, &previousAreas) != nil {
		return fiber.ErrInternalServerError
	}
	preserveLegacyPrimaryPriceLinks(req.DeliveryAreas, previousAreas)
	req.DeliveryAreas, err = normalizeProductDeliveryAreas(req.DeliveryAreas, req.InventoryCountryCode, req.FulfillmentMode, req.CurrencyCode, req.Price)
	if err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	if err = validateEnabledDeliveryMarkets(c.Context(), tx, req.DeliveryAreas); err != nil {
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	}
	tag, err := tx.Exec(c.Context(), `UPDATE products SET factory_details=CASE WHEN $28::jsonb IS NULL THEN jsonb_set(COALESCE(factory_details,'{}'::jsonb),'{video_urls}',$27::jsonb) ELSE jsonb_set(jsonb_set(COALESCE(factory_details,'{}'::jsonb),'{video_urls}',$27::jsonb),'{details}',$28::jsonb) END,title=$3,description=$4,category_path=$5,image_urls=$6,local_selling_price=$7,compare_at_price=$8,inventory_count=$9,is_flash_sale=$10,flash_sale_price=CASE WHEN $10 THEN $11::numeric ELSE NULL END,fulfillment_mode=$12,inventory_country_code=$13,inventory_city=$14,inventory_location=$15,stock_state=$16,handling_time_hours=$17,delivery_min_days=$18,delivery_max_days=$19,delivery_methods=$20,return_policy=$21,atlantic_last_mile=$22,inventory_latitude=$23,inventory_longitude=$24,local_currency_code=$25,payment_mode=COALESCE(NULLIF($26,''),payment_mode),moderation_status=CASE WHEN moderation_status IN ('pending','approved') THEN 'pending' ELSE moderation_status END,moderation_notes='',is_active=false,catalog_version=catalog_version+1,updated_at=now() WHERE id=$1::uuid AND provider_id=$2::uuid AND moderation_status<>'archived'`, c.Params("product_id"), providerID, strings.TrimSpace(req.Title), strings.TrimSpace(req.Description), req.CategoryPath, req.ImageURLs, req.Price, req.CompareAtPrice, req.InventoryCount, req.IsFlashSale, req.FlashSalePrice, req.FulfillmentMode, req.InventoryCountryCode, req.InventoryCity, req.InventoryLocation, req.StockState, req.HandlingTimeHours, req.DeliveryMinDays, req.DeliveryMaxDays, req.DeliveryMethods, req.ReturnPolicy, req.AtlanticLastMile, req.InventoryLatitude, req.InventoryLongitude, req.CurrencyCode, req.PaymentMode, mustJSONVideos(req.VideoURLs), productDetailsJSON(req.Details))
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.ErrNotFound
	}
	if err := replaceProductDeliveryAreas(c.Context(), tx, c.Params("product_id"), req.DeliveryAreas); err != nil {
		return fiber.ErrInternalServerError
	}
	if err := tx.Commit(c.Context()); err != nil {
		return fiber.ErrInternalServerError
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) SubmitMerchantProduct(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	if err := m.requirePublishingEligibility(c.Context(), providerID); err != nil {
		return err
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE products SET moderation_status='pending',is_active=false,updated_at=now() WHERE id=$1::uuid AND provider_id=$2::uuid AND moderation_status IN ('draft','rejected') AND (fulfillment_mode<>'merchant_local' OR (inventory_latitude IS NOT NULL AND inventory_longitude IS NOT NULL))`, c.Params("product_id"), providerID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusConflict, "product cannot be submitted; local stock requires a captured location")
	}
	var title, business string
	if m.db.QueryRow(c.Context(), `SELECT pr.title,p.business_name FROM products pr JOIN provider_organizations p ON p.id=pr.provider_id WHERE pr.id=$1::uuid`, c.Params("product_id")).Scan(&title, &business) == nil {
		m.queueAdminMarketplaceEmail(c.Context(), "Merchant product awaiting review", business+" submitted "+title+" for moderation.", "merchant-product-submitted:"+c.Params("product_id"))
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (m *ProviderMarketplaceController) ArchiveMerchantProduct(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	tag, err := m.db.Exec(c.Context(), `UPDATE products SET moderation_status='archived',is_active=false,catalog_version=catalog_version+1,updated_at=now() WHERE id=$1::uuid AND provider_id=$2::uuid`, c.Params("product_id"), providerID)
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

func (m *ProviderMarketplaceController) ListMyMerchantProducts(c *fiber.Ctx) error {
	return m.listMerchantProducts(c, false)
}
func (m *ProviderMarketplaceController) AdminListMerchantProducts(c *fiber.Ctx) error {
	return m.listMerchantProducts(c, true)
}
func (m *ProviderMarketplaceController) listMerchantProducts(c *fiber.Ctx, admin bool) error {
	providerID := ""
	if !admin {
		userID, _ := c.Locals("user_id").(string)
		var err error
		providerID, _, err = m.providerForUser(c.Context(), userID)
		if err != nil {
			return fiber.ErrForbidden
		}
	}
	page, err := parseAdminPage(c)
	if err != nil {
		return err
	}
	var cursorID any
	if page.CursorTime != nil {
		cursorID = page.CursorID
	}
	productID := c.Query("product_id")
	if productID != "" && uuid.Validate(productID) != nil {
		return fiber.ErrBadRequest
	}
	status := strings.ToLower(strings.TrimSpace(c.Query("status")))
	rows, err := m.db.Query(c.Context(), `SELECT p.id::text,p.provider_id::text,o.business_name,p.sku,p.title,p.description,p.category_path,p.image_urls,p.local_currency_code,p.local_selling_price,p.compare_at_price,p.inventory_count,p.is_flash_sale,p.flash_sale_price,p.moderation_status,p.moderation_notes,p.is_active,p.fulfillment_mode,p.inventory_country_code,p.inventory_city,p.inventory_location,p.stock_state,p.handling_time_hours,p.delivery_min_days,p.delivery_max_days,p.delivery_methods,p.return_policy,p.atlantic_last_mile,p.inventory_latitude::float8,p.inventory_longitude::float8,p.created_at,p.payment_mode,COALESCE((SELECT jsonb_agg(jsonb_build_object('country_code',a.country_code,'state',a.state_key,'city',a.city_key,'delivered_price',a.delivered_price,'delivery_fee',a.delivery_fee,'currency_code',a.currency_code,'uses_primary_price',COALESCE((to_jsonb(a)->>'uses_primary_price')::boolean,false)) ORDER BY a.country_code,a.state_key,a.city_key) FROM product_delivery_areas a WHERE a.product_id=p.id),'[]'::jsonb),COALESCE(to_jsonb(p)#>'{factory_details,video_urls}','[]'::jsonb),COALESCE(to_jsonb(p)#>'{factory_details,details}','{}'::jsonb) FROM products p JOIN provider_organizations o ON o.id=p.provider_id WHERE ($1 OR p.provider_id=NULLIF($2,'')::uuid) AND ($3='' OR p.moderation_status=$3) AND ($4='' OR p.sku ILIKE '%'||$4||'%' OR p.title ILIKE '%'||$4||'%') AND ($8::text='' OR p.id=NULLIF($8,'')::uuid) AND ($5::timestamptz IS NULL OR (p.created_at,p.id)<($5,$6::uuid)) ORDER BY p.created_at DESC,p.id DESC LIMIT $7`, admin, providerID, status, page.Search, page.CursorTime, cursorID, page.Limit+1, productID)
	if err != nil {
		if policyErr := providerCapacityError(err); policyErr != nil {
			return policyErr
		}
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := make([]fiber.Map, 0, page.Limit+1)
	for rows.Next() {
		var id, pid, business, sku, title, desc, moderation, notes, mode, country, city, location, stockState, returnPolicy, currency, paymentMode string
		var cats, images, deliveryMethods []string
		var price float64
		var compare, flash *float64
		var stock, handlingHours, minDays, maxDays int
		var latitude, longitude *float64
		var isFlash, active, atlanticLastMile bool
		var created time.Time
		var areasRaw, videosRaw, detailsRaw []byte
		if rows.Scan(&id, &pid, &business, &sku, &title, &desc, &cats, &images, &currency, &price, &compare, &stock, &isFlash, &flash, &moderation, &notes, &active, &mode, &country, &city, &location, &stockState, &handlingHours, &minDays, &maxDays, &deliveryMethods, &returnPolicy, &atlanticLastMile, &latitude, &longitude, &created, &paymentMode, &areasRaw, &videosRaw, &detailsRaw) != nil {
			return fiber.ErrInternalServerError
		}
		var videos []string
		_ = json.Unmarshal(videosRaw, &videos)
		var areas []productDeliveryArea
		if err := json.Unmarshal(areasRaw, &areas); err != nil {
			return fiber.ErrInternalServerError
		}
		items = append(items, fiber.Map{"id": id, "provider_id": pid, "provider_name": business, "sku": sku, "title": title, "description": desc, "category_path": cats, "image_urls": images, "video_urls": videos, "details": json.RawMessage(detailsRaw), "currency_code": currency, "local_selling_price": price, "compare_at_price": compare, "inventory_count": stock, "is_flash_sale": isFlash, "flash_sale_price": flash, "moderation_status": moderation, "moderation_notes": notes, "is_active": active, "fulfillment_mode": mode, "inventory_country_code": country, "inventory_city": city, "inventory_location": location, "inventory_latitude": latitude, "inventory_longitude": longitude, "stock_state": stockState, "handling_time_hours": handlingHours, "delivery_min_days": minDays, "delivery_max_days": maxDays, "delivery_methods": deliveryMethods, "delivery_areas": areas, "payment_mode": paymentMode, "return_policy": returnPolicy, "atlantic_last_mile": atlanticLastMile, "created_at": created})
	}
	next := ""
	if len(items) > page.Limit {
		items = items[:page.Limit]
		last := items[len(items)-1]
		next = encodeAdminCursor(last["created_at"].(time.Time), last["id"].(string))
	}
	return c.JSON(fiber.Map{"items": items, "page": fiber.Map{"limit": page.Limit, "next_cursor": next, "has_more": next != ""}})
}

func (m *ProviderMarketplaceController) AdminModerateMerchantProduct(c *fiber.Ctx) error {
	adminID, _ := c.Locals("admin_id").(string)
	var req struct {
		Status string `json:"status"`
		Notes  string `json:"notes"`
	}
	if c.BodyParser(&req) != nil {
		return fiber.ErrBadRequest
	}
	req.Status = strings.ToLower(strings.TrimSpace(req.Status))
	if req.Status != "approved" && req.Status != "rejected" && req.Status != "suspended" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "invalid moderation status")
	}
	if req.Status == "approved" {
		var owner string
		if err := m.db.QueryRow(c.Context(), `SELECT provider_id::text FROM products WHERE id=$1::uuid AND provider_id IS NOT NULL`, c.Params("product_id")).Scan(&owner); err != nil {
			return fiber.ErrNotFound
		}
		if err := m.requirePublishingEligibility(c.Context(), owner); err != nil {
			return err
		}
	}
	var providerID, title, persistedStatus string
	var updatedAt time.Time
	err := m.db.QueryRow(c.Context(), `UPDATE products SET moderation_status=$2,moderation_notes=$3,moderated_by=$4::uuid,moderated_at=now(),published_at=CASE WHEN $2='approved' THEN COALESCE(published_at,now()) ELSE published_at END,is_active=($2='approved' AND inventory_count>0),catalog_version=catalog_version+1,updated_at=now() WHERE id=$1::uuid AND provider_id IS NOT NULL AND moderation_status<>'archived' AND ($2<>'approved' OR EXISTS(SELECT 1 FROM provider_public_identity identity WHERE identity.provider_id=products.provider_id AND identity.verified AND ($5::boolean OR identity.paid_active))) RETURNING provider_id::text,title,moderation_status::text,updated_at`, c.Params("product_id"), req.Status, strings.TrimSpace(req.Notes), adminID, !m.subscriptionsRequired()).Scan(&providerID, &title, &persistedStatus, &updatedAt)
	if err == pgx.ErrNoRows {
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
	m.queueProviderActivity(c.Context(), providerID, "", "product_"+persistedStatus, "Product moderation updated", message, "product-moderation:"+c.Params("product_id")+":"+persistedStatus, map[string]any{"product_id": c.Params("product_id"), "status": persistedStatus, "notes": strings.TrimSpace(req.Notes), "title": title})
	return c.JSON(fiber.Map{"id": c.Params("product_id"), "title": title, "status": persistedStatus, "updated_at": updatedAt})
}

// ListMyMerchantOrders exposes paid merchant-fulfilment orders owned by the
// authenticated provider. It is cursor-paginated and returns immutable product
// and buyer snapshots so fulfilment remains auditable after later profile edits.
func (m *ProviderMarketplaceController) ListMyMerchantOrders(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	providerID, _, err := m.providerForUser(c.Context(), userID)
	if err != nil {
		return fiber.ErrForbidden
	}
	page, err := parseAdminPage(c)
	if err != nil {
		return err
	}
	var cursorID any
	if page.CursorTime != nil {
		cursorID = page.CursorID
	}
	rows, err := m.db.Query(c.Context(), `
		SELECT o.id::text,COALESCE(o.package_label,''),o.currency_code,o.total_amount,
			o.order_status::text,o.current_tracking_stage::text,o.fulfillment_contact_snapshot,o.created_at,
			f.id::text,f.route,f.owner,f.status,f.carrier,f.tracking_number,f.tracking_url,
			f.current_location,f.estimated_delivery_at,f.version,
			COALESCE(ml.expected_net_amount,0),ml.settlement_amount,
			COALESCE(ml.gateway_deductions,0),COALESCE(ml.settlement_status,'pending'),
			COALESCE(ml.settlement_destination,''),COALESCE(ml.settlement_note,''),ml.settlement_checked_at,
			COALESCE(jsonb_agg(jsonb_build_object('id',oi.id,'sku',oi.sku,'title',oi.title,'quantity',oi.quantity,'unit_price',oi.unit_price,'product_snapshot',oi.product_snapshot) ORDER BY oi.created_at) FILTER(WHERE oi.id IS NOT NULL),'[]'::jsonb)
		FROM orders o
		JOIN order_fulfillments f ON f.order_id=o.id
		LEFT JOIN order_items oi ON oi.order_id=o.id
		LEFT JOIN LATERAL (
			SELECT expected_net_amount,settlement_amount,gateway_deductions,settlement_status,settlement_destination,settlement_note,settlement_checked_at
			FROM merchant_ledger WHERE order_id=o.id AND event_key='order-paid:'||o.id::text
		) ml ON true
		WHERE o.provider_id=$1::uuid AND o.fulfillment_mode IN ('merchant_local','merchant_cross_border')
		  AND o.paid_at IS NOT NULL AND ($2::timestamptz IS NULL OR (o.created_at,o.id)<($2,$3::uuid))
		GROUP BY o.id,f.id,ml.expected_net_amount,ml.settlement_amount,ml.gateway_deductions,ml.settlement_status,ml.settlement_destination,ml.settlement_note,ml.settlement_checked_at
		ORDER BY o.created_at DESC,o.id DESC LIMIT $4
	`, providerID, page.CursorTime, cursorID, page.Limit+1)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "merchant orders unavailable")
	}
	defer rows.Close()
	items := make([]fiber.Map, 0, page.Limit+1)
	for rows.Next() {
		var id, label, currency, status, stage, fulfillmentID, route, owner, fulfillmentStatus, carrier, trackingNumber, trackingURL, currentLocation string
		var total, expectedSellerAmount, gatewayDeductions float64
		var payoutAmount *float64
		var settlementStatus, settlementDestination, settlementNote string
		var settlementCheckedAt *time.Time
		var contact, orderItems []byte
		var estimatedDelivery *time.Time
		var version int64
		var created time.Time
		if rows.Scan(&id, &label, &currency, &total, &status, &stage, &contact, &created, &fulfillmentID, &route, &owner, &fulfillmentStatus, &carrier, &trackingNumber, &trackingURL, &currentLocation, &estimatedDelivery, &version, &expectedSellerAmount, &payoutAmount, &gatewayDeductions, &settlementStatus, &settlementDestination, &settlementNote, &settlementCheckedAt, &orderItems) != nil {
			return fiber.ErrInternalServerError
		}
		var contactMap map[string]any
		var orderItemsValue []map[string]any
		_ = json.Unmarshal(contact, &contactMap)
		_ = json.Unmarshal(orderItems, &orderItemsValue)
		var settledAmount *float64
		if settlementStatus == "settled" {
			settledAmount = payoutAmount
		}
		items = append(items, fiber.Map{"id": id, "package_label": label, "currency_code": currency, "total_amount": total, "status": status, "tracking_stage": stage, "seller_funds": fiber.Map{"status": settlementStatus, "expected_amount": expectedSellerAmount, "payout_amount": payoutAmount, "settled_amount": settledAmount, "gateway_deductions": gatewayDeductions, "destination": settlementDestination, "note": settlementNote, "checked_at": settlementCheckedAt}, "fulfillment_contact": contactMap, "items": orderItemsValue, "fulfillment": fiber.Map{"id": fulfillmentID, "route": route, "owner": owner, "status": fulfillmentStatus, "carrier": carrier, "tracking_number": trackingNumber, "tracking_url": trackingURL, "current_location": currentLocation, "estimated_delivery_at": estimatedDelivery, "version": version}, "created_at": created})
	}
	next := ""
	if len(items) > page.Limit {
		items = items[:page.Limit]
		last := items[len(items)-1]
		next = encodeAdminCursor(last["created_at"].(time.Time), last["id"].(string))
	}
	return c.JSON(fiber.Map{"items": items, "page": fiber.Map{"limit": page.Limit, "next_cursor": next, "has_more": next != ""}})
}
