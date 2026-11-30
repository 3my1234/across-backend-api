package controllers

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A flight seller (or a flight listing) cannot be approved until the owner's ID, the CAC
// certificate and a current NCAA licence are approved. Nothing existing is changed.
func TestFlightSellerApprovalNeedsPapers(t *testing.T) {
	db := settlementTestDB(t)
	ctx := context.Background()
	must := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	blocked := func(query string, args ...any) {
		t.Helper()
		_, err := db.Exec(ctx, query, args...)
		if err == nil || !strings.Contains(err.Error(), "Flight seller verification") {
			t.Fatal("expected the flight papers rule", err)
		}
		if providerCapacityError(err) == nil {
			t.Fatal("the admin must see the reason, not a server error")
		}
	}
	must(`CREATE TABLE provider_organizations(id uuid PRIMARY KEY,verification_status text DEFAULT 'pending',is_driver boolean DEFAULT false);
 CREATE TABLE provider_listings(id uuid PRIMARY KEY,provider_id uuid,title text,category text DEFAULT '',status text DEFAULT 'pending');
 CREATE TABLE provider_verification_documents(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),provider_id uuid,document_type text,status text DEFAULT 'pending',expires_on date,created_at timestamptz DEFAULT now())`)
	old, plumber := uuid.NewString(), uuid.NewString()
	must(`INSERT INTO provider_organizations VALUES($1,'approved'),($2,'approved')`, old, plumber)
	must(`INSERT INTO provider_listings VALUES(gen_random_uuid(),$1,'Sky Tickets','Flight booking','approved')`, old)
	raw, err := os.ReadFile("../../migrations/133_flight_sellers.sql")
	if err != nil {
		t.Fatal(err)
	}
	must(string(raw))
	raw136, err := os.ReadFile("../../migrations/136_flight_iata_required.sql")
	if err != nil {
		t.Fatal(err)
	}
	must(string(raw136))
	var listings int
	if db.QueryRow(ctx, `SELECT count(*) FROM provider_listings WHERE status='approved'`).Scan(&listings); listings != 1 {
		t.Fatal("the migration must not change existing listings")
	}

	agency, listing := uuid.NewString(), uuid.NewString()
	must(`INSERT INTO provider_organizations(id,is_flight_seller) VALUES($1,true)`, agency)
	blocked(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency)
	paper := func(kind, status string, expiry any) {
		must(`INSERT INTO provider_verification_documents(provider_id,document_type,status,expires_on) VALUES($1,$2,$3,$4)`, agency, kind, status, expiry)
	}
	paper("government_id", "approved", nil)
	paper("cac_certificate", "approved", nil)
	blocked(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency)
	paper("ncaa_licence", "approved", nil)
	blocked(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency) // no expiry date
	paper("ncaa_licence", "approved", "2000-01-01")
	blocked(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency) // expired
	paper("ncaa_licence", "pending", "2999-01-01")
	blocked(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency) // the latest one counts
	paper("ncaa_licence", "approved", "2999-01-01")
	blocked(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency) // IATA missing
	paper("iata_certificate", "approved", nil)
	must(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, agency)

	// Flight listings: only from a flight seller with approved papers.
	must(`INSERT INTO provider_listings(id,provider_id,title,category) VALUES($1,$2,'Cheap flights','Travel')`, listing, agency)
	must(`UPDATE provider_listings SET status='approved' WHERE id=$1`, listing)
	plumbing := uuid.NewString()
	must(`INSERT INTO provider_listings(id,provider_id,title,category) VALUES($1,$2,'Pipes','Plumbing')`, plumbing, plumber)
	must(`UPDATE provider_listings SET status='approved' WHERE id=$1`, plumbing)
	sneaky := uuid.NewString()
	must(`INSERT INTO provider_listings(id,provider_id,title,category) VALUES($1,$2,'Air tickets to London','Travel')`, sneaky, plumber)
	blocked(`UPDATE provider_listings SET status='approved' WHERE id=$1`, sneaky)
	blocked(`INSERT INTO provider_listings(id,provider_id,title,category,status) VALUES(gen_random_uuid(),$1,'Airline seats','Travel','approved')`, plumber)
	// An approved business may choose flights later; its flight listings then need the papers.
	must(`UPDATE provider_organizations SET is_flight_seller=true WHERE id=$1`, plumber)
	blocked(`UPDATE provider_listings SET status='approved' WHERE id=$1`, sneaky)
}
