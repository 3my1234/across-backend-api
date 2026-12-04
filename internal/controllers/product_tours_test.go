package controllers

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
)

// First-time guides are remembered per account, on the server, once each.
func TestProductToursRememberedPerAccount(t *testing.T) {
	db, _, app := discoveryFixture(t)
	ctx := context.Background()
	migration, err := os.ReadFile("../../migrations/143_product_tour_views.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	tours := NewProductTourController(db)
	app.Get("/tours/seen", tours.Seen)
	app.Post("/tours/:kind/seen", tours.MarkSeen)
	a, b := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name) VALUES($1,'A'),($2,'B')`, a, b); err != nil {
		t.Fatal(err)
	}
	if got := communityCall(t, app, "GET", "/tours/seen", a, "", 200)["seen"].([]any); len(got) != 0 {
		t.Fatal("nothing seen yet", got)
	}
	communityCall(t, app, "POST", "/tours/customer/seen", a, "", 200)
	communityCall(t, app, "POST", "/tours/customer/seen", a, "", 200) // twice is fine
	communityCall(t, app, "POST", "/tours/townhall-provider/seen", a, "", 200)
	communityCall(t, app, "POST", "/tours/anything/seen", a, "", 400)
	got := communityCall(t, app, "GET", "/tours/seen", a, "", 200)["seen"].([]any)
	if len(got) != 2 || got[0] != "customer" || got[1] != "townhall-provider" {
		t.Fatal("seen guides", got)
	}
	if other := communityCall(t, app, "GET", "/tours/seen", b, "", 200)["seen"].([]any); len(other) != 0 {
		t.Fatal("another person has their own", other)
	}
}
