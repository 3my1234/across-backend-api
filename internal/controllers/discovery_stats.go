package controllers

import (
	"context"
	"time"
)

// advertStats are shown on each advert: real views, people who asked, and stars.
type advertStats struct {
	Views    int64   `json:"views"`
	Asked    int64   `json:"asked"`
	Reviews  int64   `json:"reviews"`
	Rating   float64 `json:"rating"`
	Loves    int64   `json:"loves"`
	Saves    int64   `json:"saves"`
	Comments int64   `json:"comments"`
}

// addAdvertStats fills the numbers for one page of adverts in a single query. They are
// decoration: if the query fails (or migration 132 is missing) the adverts still show.
func (d *DiscoveryController) addAdvertStats(ctx context.Context, items []discoveryItem) {
	if len(items) == 0 {
		return
	}
	var products, services []string
	for _, item := range items {
		if item.Kind == "product" {
			products = append(products, item.ID)
		} else {
			services = append(services, item.ID)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	rows, err := d.db.Query(ctx, `WITH wanted AS (
 SELECT 'product' kind,id FROM unnest($1::uuid[]) id UNION ALL SELECT 'service',id FROM unnest($2::uuid[]) id)
 SELECT w.kind,w.id::text,
  COALESCE((SELECT sum(m.views) FROM discovery_daily_metrics m WHERE m.kind=w.kind AND m.listing_id=w.id),0)::bigint,
  CASE WHEN w.kind='product' THEN (SELECT count(DISTINCT c.user_id) FROM provider_conversations c WHERE c.product_id=w.id)
   ELSE (SELECT count(DISTINCT c.user_id) FROM provider_conversations c WHERE c.listing_id=w.id) END::bigint,
  COALESCE(CASE WHEN w.kind='product' THEN (SELECT p.review_count FROM products p WHERE p.id=w.id) ELSE (SELECT l.review_count FROM provider_listings l WHERE l.id=w.id) END,0)::bigint,
  COALESCE(CASE WHEN w.kind='product' THEN (SELECT p.review_rating_sum FROM products p WHERE p.id=w.id) ELSE (SELECT l.review_rating_sum FROM provider_listings l WHERE l.id=w.id) END,0)::bigint
 FROM wanted w`, products, services)
	if err != nil {
		return
	}
	defer rows.Close()
	found := map[string]*advertStats{}
	for rows.Next() {
		var kind, id string
		var views, asked, reviews, sum int64
		if rows.Scan(&kind, &id, &views, &asked, &reviews, &sum) != nil {
			return
		}
		s := &advertStats{Views: views, Asked: asked, Reviews: reviews}
		if reviews > 0 {
			s.Rating = float64(int(float64(sum)/float64(reviews)*10+0.5)) / 10
		}
		found[kind+":"+id] = s
	}
	if rows.Err() != nil {
		return
	}
	for i := range items {
		items[i].Stats = found[items[i].Kind+":"+items[i].ID]
	}
}
