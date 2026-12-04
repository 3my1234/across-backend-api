package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func TestPublicProfilesShowOnlyPublicDetails(t *testing.T) {
	db := paidDiscoveryTestDB(t)
	ctx := context.Background()
	shop, hidden, tester, buyer := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `ALTER TABLE provider_organizations ADD COLUMN description text NOT NULL DEFAULT '', ADD COLUMN city text NOT NULL DEFAULT '', ADD COLUMN created_at timestamptz NOT NULL DEFAULT now(), ADD COLUMN phone text DEFAULT '+2348000000000', ADD COLUMN is_review_account boolean NOT NULL DEFAULT false;
 ALTER TABLE users ADD COLUMN full_name text, ADD COLUMN email text, ADD COLUMN phone text, ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();
 CREATE TABLE products(id uuid PRIMARY KEY,provider_id uuid,title text,image_urls text[] DEFAULT '{}',local_selling_price numeric,local_currency_code text DEFAULT 'NGN',review_count int DEFAULT 0,review_rating_sum int DEFAULT 0,created_at timestamptz DEFAULT now(),is_active boolean DEFAULT true,moderation_status text DEFAULT 'approved',plan_slot int DEFAULT 1,fulfillment_mode text DEFAULT 'merchant_local');
 CREATE TABLE social_profiles(user_id uuid PRIMARY KEY,handle text);
 CREATE TABLE reviews(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),user_id uuid);
 CREATE TABLE provider_listing_reviews(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),user_id uuid);`); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO provider_organizations(id,business_name,description,city) VALUES($1,'Chizzy Hotel','Rooms and halls','Abuja'),($2,'Waiting shop','','Lagos')`, []any{shop, hidden}},
		{`UPDATE provider_organizations SET verification_status='pending' WHERE id=$1`, []any{hidden}},
		{`INSERT INTO provider_organizations(id,business_name,is_review_account) VALUES($1,'Play review',true)`, []any{tester}},
		{`INSERT INTO provider_listings(id,provider_id,title,media_urls,review_count,review_rating_sum,created_at) VALUES(gen_random_uuid(),$1,'Hall',ARRAY['https://cdn.example/hall.jpg'],2,9,'2026-11-01'),(gen_random_uuid(),$1,'Draft room','{}',0,0,'2026-11-02')`, []any{shop}},
		{`UPDATE provider_listings SET status='draft' WHERE title='Draft room'`, nil},
		{`INSERT INTO products(id,provider_id,title,local_selling_price,review_count,review_rating_sum) VALUES(gen_random_uuid(),$1,'Soap',500,1,3)`, []any{shop}},
		{`INSERT INTO users(id,full_name,email,phone,avatar_url) VALUES($1,'Amaka Obi','amaka@example.com','+2348011111111','https://cdn.example/a.jpg')`, []any{buyer}},
		{`INSERT INTO social_profiles VALUES($1,'amaka')`, []any{buyer}},
		{`INSERT INTO reviews(user_id) VALUES($1); INSERT INTO provider_listing_reviews(user_id) VALUES($1)`, nil},
	} {
		if strings.Contains(s.sql, "reviews(user_id)") {
			for _, q := range strings.Split(s.sql, ";") {
				if _, err := db.Exec(ctx, q, buyer); err != nil {
					t.Fatal(err)
				}
			}
			continue
		}
		if _, err := db.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatal(s.sql, err)
		}
	}
	app := fiber.New()
	m := &ProviderMarketplaceController{db: db}
	app.Get("/providers/:provider_id/profile", m.ProviderProfile)
	app.Get("/users/:user_id/profile", m.UserProfile)
	get := func(path string) (int, map[string]any, string) {
		res, err := app.Test(httptest.NewRequest("GET", path, nil), -1)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		return res.StatusCode, body, string(raw)
	}
	code, body, raw := get("/providers/" + shop + "/profile")
	if code != 200 {
		t.Fatal(code, raw)
	}
	posts, _ := body["posts"].([]any)
	if len(posts) != 2 || body["about"] != "Rooms and halls" || body["city"] != "Abuja" || body["review_count"].(float64) != 3 || body["average_rating"].(float64) != 4 {
		t.Fatal("live posts, about text and combined rating expected", raw)
	}
	if identity, _ := body["provider_identity"].(map[string]any); identity == nil || identity["name"] != "Chizzy Hotel" {
		t.Fatal("the badge and pictures come with the page", raw)
	}
	// Grid tiles: a video mark and the real view count, like a TikTok profile.
	if _, err := db.Exec(ctx, `ALTER TABLE provider_listings ADD COLUMN IF NOT EXISTS attributes jsonb DEFAULT '{}'; UPDATE provider_listings SET attributes='{"video_urls":["https://v.example/a.m3u8"]}' WHERE title='Hall'; CREATE TABLE IF NOT EXISTS discovery_daily_metrics(kind text,listing_id uuid,day date DEFAULT current_date,views bigint DEFAULT 0); INSERT INTO discovery_daily_metrics(kind,listing_id,views) SELECT 'service',id,7 FROM provider_listings WHERE title='Hall'`); err != nil {
		t.Fatal(err)
	}
	_, grid, gridRaw := get("/providers/" + shop + "/profile")
	for _, item := range grid["posts"].([]any) {
		post := item.(map[string]any)
		if post["title"] == "Hall" && (post["has_video"] != true || post["views"].(float64) != 7) {
			t.Fatal("hall has a video and 7 views", gridRaw)
		}
		if post["title"] == "Soap" && (post["has_video"] != false || post["views"].(float64) != 0) {
			t.Fatal("soap has no video and no views", gridRaw)
		}
	}
	if strings.Contains(raw, "Draft room") || strings.Contains(raw, "+234") {
		t.Fatal("drafts and phone numbers must never show", raw)
	}
	for _, id := range []string{hidden, tester, uuid.NewString()} {
		if code, _, raw := get("/providers/" + id + "/profile"); code != 404 {
			t.Fatal("unapproved, review-test and missing businesses are not found", code, raw)
		}
	}
	code, body, raw = get("/users/" + buyer + "/profile")
	if code != 200 || body["name"] != "Amaka Obi" || body["handle"] != "amaka" || body["review_count"].(float64) != 2 {
		t.Fatal(code, raw)
	}
	if strings.Contains(raw, "example.com\",") || strings.Contains(raw, "amaka@") || strings.Contains(raw, "+234") {
		t.Fatal("email and phone must never show", raw)
	}
	if code, _, _ := get("/users/" + uuid.NewString() + "/profile"); code != 404 {
		t.Fatal("missing person is not found", code)
	}
	if code, _, _ := get("/users/not-a-uuid/profile"); code != 400 {
		t.Fatal("bad id", code)
	}
}
