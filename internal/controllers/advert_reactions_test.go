package controllers

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
)

// Hearts and saves: once per person, counted on the advert, saved list newest first.
func TestAdvertReactionsLoveSaveAndCounts(t *testing.T) {
	db, d, app := discoveryFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	migration, err := os.ReadFile("../../migrations/140_advert_reactions.sql")
	if err != nil {
		t.Fatal(err)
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
	// Before migration 140 the advert still shows, without counts.
	if stats, ok := viewer()["stats"].(map[string]any); ok && stats["loves"] != nil && stats["loves"].(float64) != 0 {
		t.Fatal("no loves without the table", stats)
	}
	exec(string(migration))

	reactions := NewAdvertReactionController(db)
	app.Get("/adverts/reactions/mine", reactions.Mine)
	app.Get("/adverts/saved", reactions.Saved)
	app.Post("/adverts/:kind/:id/:reaction", reactions.Add)
	app.Delete("/adverts/:kind/:id/:reaction", reactions.Remove)

	a, b := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO users(id,full_name) VALUES($1,'A'),($2,'B')`, a, b)
	path := "/adverts/product/" + product
	if got := communityCall(t, app, "POST", path+"/love", a, "", 200); got["count"].(float64) != 1 {
		t.Fatal("first heart", got)
	}
	communityCall(t, app, "POST", path+"/love", a, "", 200) // twice counts once
	if got := communityCall(t, app, "POST", path+"/love", b, "", 200); got["count"].(float64) != 2 {
		t.Fatal("second heart", got)
	}
	communityCall(t, app, "POST", path+"/save", a, "", 200)
	communityCall(t, app, "POST", path+"/like", a, "", 400)
	communityCall(t, app, "POST", "/adverts/product/"+uuid.NewString()+"/love", a, "", 404)

	stats := viewer()["stats"].(map[string]any)
	if stats["loves"].(float64) != 2 || stats["saves"].(float64) != 1 {
		t.Fatal("counts on the advert", stats)
	}
	mine := communityCall(t, app, "GET", "/adverts/reactions/mine?items=product:"+product+",bad:x", a, "", 200)
	if len(mine["loved"].([]any)) != 1 || len(mine["saved"].([]any)) != 1 {
		t.Fatal("mine", mine)
	}
	saved := communityCall(t, app, "GET", "/adverts/saved", a, "", 200)["items"].([]any)
	if len(saved) != 1 || saved[0].(map[string]any)["title"] != "Shoes" || saved[0].(map[string]any)["available"] != true || saved[0].(map[string]any)["provider_name"] != "Shop" {
		t.Fatal("saved list", saved)
	}
	if got := communityCall(t, app, "DELETE", path+"/love", b, "", 200); got["count"].(float64) != 1 || got["on"] != false {
		t.Fatal("un-heart", got)
	}
	// A taken-down listing stays in the saved list as unavailable, and can be removed.
	exec(`UPDATE products SET is_active=false WHERE id=$1`, product)
	saved = communityCall(t, app, "GET", "/adverts/saved", a, "", 200)["items"].([]any)
	if len(saved) != 1 || saved[0].(map[string]any)["available"] != false {
		t.Fatal("unavailable saved", saved)
	}
	communityCall(t, app, "DELETE", path+"/save", a, "", 200)
	if saved = communityCall(t, app, "GET", "/adverts/saved", a, "", 200)["items"].([]any); len(saved) != 0 {
		t.Fatal("removed", saved)
	}
	_ = d
}
