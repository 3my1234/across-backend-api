package controllers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// Adverts carry real views (once per person a day), people who asked, and stars.
func TestAdvertStatsViewsAskedAndStars(t *testing.T) {
	db, d, app := discoveryFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE products ADD COLUMN factory_details jsonb DEFAULT '{}'`)
	provider, owner, plan, sub, product := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO users(id,full_name) VALUES($1,'Owner')`, owner)
	exec(`INSERT INTO provider_organizations(id,owner_user_id,business_name,verification_status) VALUES($1,$2,'Shop','approved')`, provider, owner)
	exec(`INSERT INTO provider_members(provider_id,user_id,role) VALUES($1,$2,'owner')`, provider, owner)
	exec(`INSERT INTO provider_subscription_plans(id,code,listing_limit,badge_tier) VALUES($1,'provider-diamond',60,'diamond')`, plan)
	exec(`INSERT INTO provider_subscriptions(id,provider_id,plan_id,status,current_period_end) VALUES($1,$2,$3,'active',now()+interval '1 month')`, sub, provider, plan)
	exec(`INSERT INTO provider_subscription_payments VALUES($1,5000,'NGN')`, sub)
	exec(`INSERT INTO products(id,provider_id,title,is_active,moderation_status,published_at) VALUES($1,$2,'Shoes',true,'approved',now())`, product, provider)
	exec(`INSERT INTO product_delivery_areas(product_id,country_code) VALUES($1,'NG')`, product)
	viewer := func() map[string]any {
		t.Helper()
		page := communityCall(t, app, "GET", "/discovery?country_code=NG&sponsored_viewer=1&session="+uuid.NewString(), "", "", 200)["promoted"].([]any)
		if len(page) != 1 {
			t.Fatal("one advert", page)
		}
		return page[0].(map[string]any)
	}
	// Without the extra tables the numbers are simply missing: the advert still shows.
	if _, ok := viewer()["stats"]; ok {
		t.Fatal("no stats without their sources")
	}
	exec(`ALTER TABLE products ADD COLUMN IF NOT EXISTS review_count int DEFAULT 0, ADD COLUMN IF NOT EXISTS review_rating_sum int DEFAULT 0`)
	exec(`ALTER TABLE provider_listings ADD COLUMN IF NOT EXISTS review_count int DEFAULT 0, ADD COLUMN IF NOT EXISTS review_rating_sum int DEFAULT 0`)
	exec(`CREATE TABLE IF NOT EXISTS provider_conversations(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),user_id uuid,listing_id uuid,product_id uuid)`)
	exec(`ALTER TABLE provider_conversations ADD COLUMN IF NOT EXISTS product_id uuid`)
	exec(`UPDATE products SET review_count=3,review_rating_sum=14 WHERE id=$1`, product)
	a, b := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO provider_conversations(id,user_id,product_id) VALUES(gen_random_uuid(),$1,$3),(gen_random_uuid(),$1,$3),(gen_random_uuid(),$2,$3)`, a, b, product)
	// Two people watch; one of them sends the view three times and on two placements' worth of retries.
	view := func(session string) {
		receipt := d.signReceipt(discoveryReceipt{"product", product, provider, session, "promoted", time.Now().Unix()})
		raw, _ := json.Marshal(fiber.Map{"events": []fiber.Map{{"receipt": receipt, "type": "view"}}})
		communityCall(t, app, "POST", "/events", "", string(raw), 204)
	}
	first, second := "aa", "bb"
	for len(first) < 64 {
		first, second = first+"aa", second+"bb"
	}
	view(first)
	view(first)
	view(first)
	view(second)
	stats := viewer()["stats"].(map[string]any)
	if stats["views"].(float64) != 2 || stats["asked"].(float64) != 2 || stats["reviews"].(float64) != 3 || stats["rating"].(float64) != 4.7 {
		t.Fatal("2 people viewed, 2 people asked, 3 reviews averaging 4.7", stats)
	}
	// The Home row the full-screen viewer opens with carries the same numbers.
	row := communityCall(t, app, "GET", "/discovery?country_code=NG&session="+uuid.NewString(), "", "", 200)["promoted"].([]any)
	if len(row) != 1 || row[0].(map[string]any)["stats"].(map[string]any)["asked"].(float64) != 2 {
		t.Fatal("Home-row adverts carry the numbers", row)
	}
	summary := communityCall(t, app, "GET", "/provider", owner, "", 200)["metrics"].(map[string]any)
	if summary["views"].(float64) != 2 {
		t.Fatal("the provider sees the same view count", summary)
	}
	raw, _ := json.Marshal(fiber.Map{"events": []fiber.Map{{"receipt": "x", "type": "view"}}})
	communityCall(t, app, "POST", "/events", "", string(raw), 401)
}
