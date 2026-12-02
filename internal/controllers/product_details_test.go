package controllers

import (
	"context"
	"strings"
	"testing"
)

func TestProductDetailsAreCleanedAndBounded(t *testing.T) {
	req := validMerchantProductPayload()
	req.Details = &productDetails{Condition: " New ", Brand: " Samsung ", Colors: []string{"Red", " red ", "", "Blue"}, Sizes: []string{"M", "L"}}
	if err := validateMerchantProduct(req); err != nil {
		t.Fatal(err)
	}
	if req.Details.Condition != "new" || req.Details.Brand != "Samsung" || strings.Join(req.Details.Colors, ",") != "Red,Blue" || len(req.Details.Sizes) != 2 {
		t.Fatalf("details not cleaned: %+v", req.Details)
	}
	req.Details = &productDetails{Condition: "broken"}
	if validateMerchantProduct(req) == nil {
		t.Fatal("unknown condition must be rejected")
	}
	req.Details = &productDetails{Colors: []string{strings.Repeat("x", 41)}}
	if validateMerchantProduct(req) == nil {
		t.Fatal("long colour must be rejected")
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = strings.Repeat("s", i+1)
	}
	req.Details = &productDetails{Sizes: many}
	if validateMerchantProduct(req) == nil {
		t.Fatal("more than 20 sizes must be rejected")
	}
	req.Details = nil
	if err := validateMerchantProduct(req); err != nil || productDetailsJSON(nil) != nil {
		t.Fatal("older apps without details still save", err)
	}
}

// An update from an older app (no details) keeps the saved details; a newer app replaces them.
func TestProductDetailsUpdateKeepsSavedDetailsForOlderApps(t *testing.T) {
	db := settlementTestDB(t)
	expr := `SELECT (CASE WHEN $2::jsonb IS NULL THEN jsonb_set(COALESCE($1::jsonb,'{}'::jsonb),'{video_urls}','[]'::jsonb) ELSE jsonb_set(jsonb_set(COALESCE($1::jsonb,'{}'::jsonb),'{video_urls}','[]'::jsonb),'{details}',$2::jsonb) END)->'details'->>'brand'`
	saved := `{"video_urls":["v"],"details":{"brand":"Old"}}`
	var brand *string
	if err := db.QueryRow(context.Background(), expr, saved, nil).Scan(&brand); err != nil || brand == nil || *brand != "Old" {
		t.Fatal("older app update must keep details", err, brand)
	}
	if err := db.QueryRow(context.Background(), expr, saved, productDetailsJSON(&productDetails{Brand: "New"})).Scan(&brand); err != nil || brand == nil || *brand != "New" {
		t.Fatal("newer app update must replace details", err, brand)
	}
}

func TestServiceIncludesAndHoursAreBounded(t *testing.T) {
	base := func() listingPayload {
		return listingPayload{ListingType: "artisan", Title: "Plumbing", Description: "Fix pipes", City: "Abuja", State: "FCT", CountryCode: "NG", MediaURLs: []string{"https://media.atlxpres.com/a.jpg"}, Attributes: map[string]any{}}
	}
	req := base()
	req.Attributes["includes"] = []any{"Inspection", "Labour"}
	req.Attributes["working_hours"] = "Mon-Sat, 8am-6pm"
	if err := validateListing(req); err != nil && strings.Contains(err.Error(), "included") {
		t.Fatal(err)
	}
	req.Attributes["includes"] = []any{strings.Repeat("x", 121)}
	if err := validateListing(req); err == nil || !strings.Contains(err.Error(), "included") {
		t.Fatal("long included item must be rejected", err)
	}
	req = base()
	req.Attributes["working_hours"] = strings.Repeat("h", 201)
	if err := validateListing(req); err == nil || !strings.Contains(err.Error(), "hours") {
		t.Fatal("long hours must be rejected", err)
	}
}
