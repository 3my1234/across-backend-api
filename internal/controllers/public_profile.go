package controllers

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Public profile pages, like on social apps: anyone sees a business's name,
// pictures, about text, city, rating and its live posts; a signed-in person
// sees another customer's name, picture, username and join date. Phone numbers,
// emails, addresses, birthdays and documents are never part of these pages.

// ProviderProfile returns a business's public page. Businesses that are not
// approved, are switched off, or are app-review test accounts are not found.
func (m *ProviderMarketplaceController) ProviderProfile(c *fiber.Ctx) error {
	id := c.Params("provider_id")
	if _, err := uuid.Parse(id); err != nil {
		return fiber.ErrBadRequest
	}
	ctx, cancel := context.WithTimeout(c.Context(), 5*time.Second)
	defer cancel()
	var about, city, state string
	var since time.Time
	var reviewCount, reviewSum int64
	err := m.db.QueryRow(ctx, `SELECT p.description,p.city,COALESCE(to_jsonb(p)->>'state',''),p.created_at,
		COALESCE((SELECT sum(l.review_count) FROM provider_listings l WHERE l.provider_id=p.id AND l.status='approved'),0)+COALESCE((SELECT sum(x.review_count) FROM products x WHERE x.provider_id=p.id AND x.moderation_status='approved' AND x.is_active),0),
		COALESCE((SELECT sum(l.review_rating_sum) FROM provider_listings l WHERE l.provider_id=p.id AND l.status='approved'),0)+COALESCE((SELECT sum(x.review_rating_sum) FROM products x WHERE x.provider_id=p.id AND x.moderation_status='approved' AND x.is_active),0)
		FROM provider_organizations p WHERE p.id=$1::uuid AND p.verification_status='approved' AND p.is_active AND NOT COALESCE((to_jsonb(p)->>'is_review_account')::boolean,false)`, id).Scan(&about, &city, &state, &since, &reviewCount, &reviewSum)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(fiber.StatusNotFound, "This business page is not available.")
	}
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "This page did not load. Please try again.")
	}
	rows, err := m.db.Query(ctx, `WITH ident AS (SELECT listing_limit FROM provider_public_identity WHERE provider_id=$1::uuid),
		live AS (SELECT $2::boolean OR EXISTS(SELECT 1 FROM provider_subscriptions s WHERE s.provider_id=$1::uuid AND s.status='active' AND s.current_period_end>now()) ok)
		SELECT * FROM (
		SELECT 'service' kind,l.id::text,l.title,COALESCE(l.media_urls[1],''),l.price::float8,l.currency_code,l.review_count,l.review_rating_sum,l.created_at,COALESCE(jsonb_array_length(CASE WHEN jsonb_typeof(to_jsonb(l)#>'{attributes,video_urls}')='array' THEN to_jsonb(l)#>'{attributes,video_urls}' END),0)>0 has_video FROM provider_listings l
		WHERE l.provider_id=$1::uuid AND l.status='approved' AND l.plan_slot<=COALESCE((SELECT listing_limit FROM ident),1) AND (SELECT ok FROM live)
		UNION ALL
		SELECT 'product',x.id::text,x.title,COALESCE(x.image_urls[1],''),x.local_selling_price::float8,x.local_currency_code,x.review_count,x.review_rating_sum,x.created_at,COALESCE(jsonb_array_length(CASE WHEN jsonb_typeof(to_jsonb(x)#>'{factory_details,video_urls}')='array' THEN to_jsonb(x)#>'{factory_details,video_urls}' END),0)>0 FROM products x
		WHERE x.provider_id=$1::uuid AND x.is_active AND x.moderation_status='approved' AND x.plan_slot<=COALESCE((SELECT listing_limit FROM ident),1) AND x.fulfillment_mode IN ('merchant_local','merchant_cross_border') AND (SELECT ok FROM live)
		) posts ORDER BY created_at DESC,id DESC LIMIT 30`, id, !m.subscriptionsRequired())
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "This page did not load. Please try again.")
	}
	defer rows.Close()
	posts := []fiber.Map{}
	images := (&CatalogController{s3: m.s3})
	for rows.Next() {
		var kind, postID, title, image, currency string
		var price *float64
		var count, sum int
		var created time.Time
		var hasVideo bool
		if err := rows.Scan(&kind, &postID, &title, &image, &price, &currency, &count, &sum, &created, &hasVideo); err != nil {
			return fiber.ErrInternalServerError
		}
		if image != "" && m.s3 != nil {
			if urls := images.normalizeImageURLs([]string{image}); len(urls) > 0 {
				image = urls[0]
			}
		}
		posts = append(posts, fiber.Map{"kind": kind, "id": postID, "title": title, "image_url": image, "price": price, "currency": currency, "review_count": count, "average_rating": serviceAverageRating(count, sum), "has_video": hasVideo})
	}
	if rows.Err() != nil {
		return fiber.ErrInternalServerError
	}
	rows.Close()
	addProfilePostViews(ctx, m, posts)
	rating := 0.0
	if reviewCount > 0 {
		rating = math.Round(float64(reviewSum)/float64(reviewCount)*10) / 10
	}
	c.Set("Cache-Control", "public, max-age=60")
	c.Locals("public_provider_media", true)
	return providerIdentityJSON(c, m.db, fiber.Map{"provider_id": id, "about": about, "city": city, "state": state, "member_since": since, "review_count": reviewCount, "average_rating": rating, "posts": posts}, m.s3)
}

// UserProfile returns another customer's public card for signed-in people.
func (m *ProviderMarketplaceController) UserProfile(c *fiber.Ctx) error {
	id := c.Params("user_id")
	if _, err := uuid.Parse(id); err != nil {
		return fiber.ErrBadRequest
	}
	ctx, cancel := context.WithTimeout(c.Context(), 5*time.Second)
	defer cancel()
	var name, avatar, handle string
	var since time.Time
	var reviews int64
	err := m.db.QueryRow(ctx, `SELECT COALESCE(NULLIF(u.full_name,''),'ATL Xpres customer'),COALESCE(u.avatar_url,''),COALESCE((SELECT sp.handle FROM social_profiles sp WHERE sp.user_id=u.id AND sp.handle !~ '^atl_[0-9a-f]{32}$'),''),u.created_at,
		(SELECT count(*) FROM provider_listing_reviews r WHERE r.user_id=u.id)+(SELECT count(*) FROM reviews r WHERE r.user_id=u.id)
		FROM users u WHERE u.id=$1::uuid`, id).Scan(&name, &avatar, &handle, &since, &reviews)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(fiber.StatusNotFound, "This person is no longer on ATL Xpres.")
	}
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "This page did not load. Please try again.")
	}
	if avatar != "" && m.s3 != nil {
		if urls := (&CatalogController{s3: m.s3}).normalizeImageURLs([]string{avatar}); len(urls) > 0 {
			avatar = urls[0]
		}
	}
	c.Set("Cache-Control", "private, max-age=60")
	return c.JSON(fiber.Map{"user_id": id, "name": name, "avatar_url": avatar, "handle": handle, "member_since": since, "review_count": reviews})
}

// addProfilePostViews adds each post's real view count, as on TikTok profile grids.
// It is decoration: if the numbers cannot be read the page still shows.
func addProfilePostViews(ctx context.Context, m *ProviderMarketplaceController, posts []fiber.Map) {
	if len(posts) == 0 {
		return
	}
	kinds, ids := make([]string, 0, len(posts)), make([]string, 0, len(posts))
	for _, post := range posts {
		kinds, ids = append(kinds, post["kind"].(string)), append(ids, post["id"].(string))
	}
	ctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	rows, err := m.db.Query(ctx, `SELECT w.kind||':'||w.id::text,COALESCE(sum(d.views),0)::bigint FROM unnest($1::text[],$2::uuid[]) w(kind,id) JOIN discovery_daily_metrics d ON d.kind=w.kind AND d.listing_id=w.id GROUP BY 1`, kinds, ids)
	if err != nil {
		return
	}
	defer rows.Close()
	views := map[string]int64{}
	for rows.Next() {
		var key string
		var n int64
		if rows.Scan(&key, &n) != nil {
			return
		}
		views[key] = n
	}
	if rows.Err() != nil {
		return
	}
	for _, post := range posts {
		post["views"] = views[post["kind"].(string)+":"+post["id"].(string)]
	}
}
