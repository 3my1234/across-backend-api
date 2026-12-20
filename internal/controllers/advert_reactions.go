package controllers

import (
	"context"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AdvertReactionController keeps hearts and saves on adverts: once per person per
// listing, counted on each advert, and a list of the person's saved adverts.
type AdvertReactionController struct{ db *pgxpool.Pool }

func NewAdvertReactionController(db *pgxpool.Pool) *AdvertReactionController {
	return &AdvertReactionController{db: db}
}

const maxSavedAdverts = 100

// advertKind: products and services are adverts; events (migration 151) share their
// hearts, saves and comments.
func advertKind(kind string) bool { return kind == "product" || kind == "service" || kind == "event" }

func reactionParams(c *fiber.Ctx) (kind, id, reaction string, err error) {
	kind, id, reaction = c.Params("kind"), c.Params("id"), c.Params("reaction")
	if !advertKind(kind) || uuid.Validate(id) != nil || (reaction != "love" && reaction != "save") {
		return "", "", "", fiber.ErrBadRequest
	}
	return kind, id, reaction, nil
}

// listingExists only accepts listings people can still see.
func (a *AdvertReactionController) listingExists(ctx context.Context, kind, id string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM products WHERE id=$1::uuid AND is_active AND published_at IS NOT NULL AND moderation_status='approved')`
	if kind == "service" {
		query = `SELECT EXISTS(SELECT 1 FROM provider_listings WHERE id=$1::uuid AND published_at IS NOT NULL AND status='approved')`
	}
	if kind == "event" {
		query = `SELECT EXISTS(SELECT 1 FROM community_events WHERE id=$1::uuid AND state='live' AND ends_at>clock_timestamp())`
	}
	var ok bool
	err := a.db.QueryRow(ctx, query, id).Scan(&ok)
	return ok, err
}

func (a *AdvertReactionController) Add(c *fiber.Ctx) error    { return a.set(c, true) }
func (a *AdvertReactionController) Remove(c *fiber.Ctx) error { return a.set(c, false) }

func (a *AdvertReactionController) set(c *fiber.Ctx, on bool) error {
	userID, _ := c.Locals("user_id").(string)
	kind, id, reaction, err := reactionParams(c)
	if err != nil {
		return err
	}
	if on {
		exists, err := a.listingExists(c.Context(), kind, id)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		if !exists {
			return fiber.NewError(fiber.StatusNotFound, "This advert is no longer available")
		}
		if reaction == "save" {
			var saved int
			if err := a.db.QueryRow(c.Context(), `SELECT count(*) FROM advert_reactions WHERE user_id=$1::uuid AND reaction='save'`, userID).Scan(&saved); err != nil {
				return fiber.ErrInternalServerError
			}
			if saved >= maxSavedAdverts {
				return fiber.NewError(fiber.StatusUnprocessableEntity, "You can keep up to 100 saved adverts. Remove some first.")
			}
		}
		_, err = a.db.Exec(c.Context(), `INSERT INTO advert_reactions(kind,listing_id,user_id,reaction) VALUES($1,$2::uuid,$3::uuid,$4) ON CONFLICT DO NOTHING`, kind, id, userID, reaction)
	} else {
		_, err = a.db.Exec(c.Context(), `DELETE FROM advert_reactions WHERE kind=$1 AND listing_id=$2::uuid AND user_id=$3::uuid AND reaction=$4`, kind, id, userID, reaction)
	}
	if err != nil {
		return fiber.ErrInternalServerError
	}
	// One row from the running totals, however many hearts the advert has.
	var n int64
	if err := a.db.QueryRow(c.Context(), `SELECT COALESCE((SELECT CASE WHEN $3='love' THEN loves ELSE saves END FROM advert_reaction_counts WHERE kind=$1 AND listing_id=$2::uuid),0)`, kind, id, reaction).Scan(&n); err != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"on": on, "count": n})
}

// Mine says which of the given adverts (kind:id, up to 50) the person hearted or saved.
func (a *AdvertReactionController) Mine(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	kinds, ids := advertItems(c)
	loved, saved := []string{}, []string{}
	if len(ids) > 0 {
		// Every part of the primary key is given, so each check is one index lookup
		// even on an advert with millions of hearts.
		rows, err := a.db.Query(c.Context(), `SELECT r.kind||':'||r.listing_id::text,r.reaction
 FROM unnest($2::text[],$3::uuid[]) w(kind,id) CROSS JOIN (VALUES ('love'),('save')) x(reaction)
 JOIN advert_reactions r ON r.kind=w.kind AND r.listing_id=w.id AND r.reaction=x.reaction AND r.user_id=$1::uuid`, userID, kinds, ids)
		if err != nil {
			return fiber.ErrInternalServerError
		}
		defer rows.Close()
		for rows.Next() {
			var key, reaction string
			if rows.Scan(&key, &reaction) != nil {
				return fiber.ErrInternalServerError
			}
			if reaction == "love" {
				loved = append(loved, key)
			} else {
				saved = append(saved, key)
			}
		}
		if rows.Err() != nil {
			return fiber.ErrInternalServerError
		}
	}
	return c.JSON(fiber.Map{"loved": loved, "saved": saved})
}

type savedAdvert struct {
	Kind         string   `json:"kind"`
	ID           string   `json:"id"`
	ProviderID   string   `json:"provider_id"`
	ProviderName string   `json:"provider_name"`
	Title        string   `json:"title"`
	City         string   `json:"city"`
	Images       []string `json:"image_urls"`
	Price        *float64 `json:"price"`
	Currency     string   `json:"currency"`
	Available    bool     `json:"available"`
	SavedAt      string   `json:"saved_at"`
}

// Saved lists the person's saved adverts, newest first. Listings that were taken
// down stay in the list, marked unavailable, so the person can remove them.
func (a *AdvertReactionController) Saved(c *fiber.Ctx) error {
	userID, _ := c.Locals("user_id").(string)
	rows, err := a.db.Query(c.Context(), `SELECT r.kind,r.listing_id::text,COALESCE(x.provider_id::text,''),COALESCE(o.business_name,''),COALESCE(x.title,''),COALESCE(x.city,''),COALESCE(x.images,'{}'),x.price,COALESCE(x.currency,''),COALESCE(x.available,false),r.created_at
 FROM advert_reactions r
 LEFT JOIN LATERAL (
  SELECT p.provider_id,p.title,p.inventory_city city,p.image_urls images,p.local_selling_price::float8 price,p.local_currency_code currency,
   (p.is_active AND p.published_at IS NOT NULL AND p.moderation_status='approved') available
  FROM products p WHERE r.kind='product' AND p.id=r.listing_id
  UNION ALL
  SELECT l.provider_id,l.title,l.city,l.media_urls,l.price::float8,l.currency_code,(l.published_at IS NOT NULL AND l.status='approved')
  FROM provider_listings l WHERE r.kind='service' AND l.id=r.listing_id) x ON true
 LEFT JOIN provider_organizations o ON o.id=x.provider_id
 WHERE r.user_id=$1::uuid AND r.reaction='save' AND r.kind IN('product','service') ORDER BY r.created_at DESC LIMIT $2`, userID, maxSavedAdverts)
	if err != nil {
		return fiber.ErrInternalServerError
	}
	defer rows.Close()
	items := []savedAdvert{}
	for rows.Next() {
		var item savedAdvert
		var at time.Time
		if err := rows.Scan(&item.Kind, &item.ID, &item.ProviderID, &item.ProviderName, &item.Title, &item.City, &item.Images, &item.Price, &item.Currency, &item.Available, &at); err != nil {
			return fiber.ErrInternalServerError
		}
		if item.Title == "" {
			item.Available = false
		}
		item.SavedAt = at.UTC().Format(time.RFC3339)
		items = append(items, item)
	}
	if rows.Err() != nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(fiber.Map{"items": items})
}

// addAdvertReactionCounts fills heart, save and comment counts. The comment total is
// read through to_jsonb so these counts keep working before migration 148 is applied. Like the other numbers they are
// decoration: without migration 140 the adverts simply show no counts.
func (d *DiscoveryController) addAdvertReactionCounts(ctx context.Context, items []discoveryItem) {
	if len(items) == 0 {
		return
	}
	kinds, ids := make([]string, 0, len(items)), make([]string, 0, len(items))
	for _, item := range items {
		kinds, ids = append(kinds, item.Kind), append(ids, item.ID)
	}
	ctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	rows, err := d.db.Query(ctx, `SELECT t.kind||':'||t.listing_id::text,t.loves,t.saves,COALESCE((to_jsonb(t)->>'comments')::bigint,0)
 FROM unnest($1::text[],$2::uuid[]) w(kind,id) JOIN advert_reaction_counts t ON t.kind=w.kind AND t.listing_id=w.id`, kinds, ids)
	if err != nil {
		return
	}
	defer rows.Close()
	counts := map[string][3]int64{}
	for rows.Next() {
		var key string
		var loves, saves, comments int64
		if rows.Scan(&key, &loves, &saves, &comments) != nil {
			return
		}
		counts[key] = [3]int64{loves, saves, comments}
	}
	if rows.Err() != nil {
		return
	}
	for i := range items {
		n, ok := counts[items[i].Kind+":"+items[i].ID]
		if !ok {
			continue
		}
		if items[i].Stats == nil {
			items[i].Stats = &advertStats{}
		}
		items[i].Stats.Loves, items[i].Stats.Saves, items[i].Stats.Comments = n[0], n[1], n[2]
	}
}

type advertCounts struct {
	Loves    int64 `json:"loves"`
	Saves    int64 `json:"saves"`
	Views    int64 `json:"views"`
	Comments int64 `json:"comments"`
}

// loadAdvertCounts reads the live heart, save and view numbers for up to 50 adverts.
// Each advert costs one row of running totals plus at most 270 daily view rows (90
// days x 3 placements) found by index, so the cost does not grow with popularity.
func loadAdvertCounts(ctx context.Context, db *pgxpool.Pool, kinds, ids []string) (map[string]advertCounts, error) {
	rows, err := db.Query(ctx, `SELECT w.kind||':'||w.id::text,
 COALESCE(t.loves,0),COALESCE(t.saves,0),COALESCE((to_jsonb(t)->>'comments')::bigint,0),
 COALESCE((SELECT sum(m.views) FROM discovery_daily_metrics m WHERE m.kind=w.kind AND m.listing_id=w.id),0)::bigint
 FROM unnest($1::text[],$2::uuid[]) w(kind,id) LEFT JOIN advert_reaction_counts t ON t.kind=w.kind AND t.listing_id=w.id`, kinds, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]advertCounts{}
	for rows.Next() {
		var key string
		var n advertCounts
		if err := rows.Scan(&key, &n.Loves, &n.Saves, &n.Comments, &n.Views); err != nil {
			return nil, err
		}
		counts[key] = n
	}
	return counts, rows.Err()
}

// advertItems reads "kind:id,kind:id" (up to 50) from the items query value.
func advertItems(c *fiber.Ctx) (kinds, ids []string) {
	seen := map[string]bool{}
	for _, key := range strings.Split(c.Query("items"), ",") {
		kind, id, ok := strings.Cut(strings.TrimSpace(key), ":")
		if !ok || !advertKind(kind) || uuid.Validate(id) != nil || seen[kind+id] {
			continue
		}
		seen[kind+id] = true
		kinds, ids = append(kinds, kind), append(ids, id)
		if len(ids) == 50 {
			break
		}
	}
	return kinds, ids
}

// Counts gives the current hearts, saves and views for adverts already on screen, so
// numbers stay right when the app shows a list it loaded earlier. Counts are public.
func (a *AdvertReactionController) Counts(c *fiber.Ctx) error {
	c.Set("Cache-Control", "no-store")
	kinds, ids := advertItems(c)
	counts := map[string]advertCounts{}
	if len(ids) > 0 {
		ctx, cancel := context.WithTimeout(c.Context(), 3*time.Second)
		defer cancel()
		var err error
		if counts, err = loadAdvertCounts(ctx, a.db, kinds, ids); err != nil {
			return fiber.NewError(fiber.StatusServiceUnavailable, "Counts are not available right now")
		}
	}
	return c.JSON(fiber.Map{"counts": counts})
}
