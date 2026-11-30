package controllers

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
)

func TestProviderFreeMonthGrantedOnceAndPaidPlanWins(t *testing.T) {
	db := settlementTestDB(t)
	ctx := context.Background()
	must := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err, query[:min(len(query), 90)])
		}
	}
	must(`CREATE TABLE users(id uuid PRIMARY KEY,email text,avatar_url text);
 CREATE TABLE provider_organizations(id uuid PRIMARY KEY,business_name text DEFAULT 'Shop',logo_url text,owner_user_id uuid,is_active boolean DEFAULT true,verification_status text DEFAULT 'pending');
 CREATE TABLE provider_listings(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),provider_id uuid,plan_slot int,status text,published_at timestamptz);
 CREATE TABLE products(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),provider_id uuid,plan_slot int,moderation_status text,published_at timestamptz);
 CREATE TABLE user_safety_holds(user_id uuid PRIMARY KEY,cleared_at timestamptz);
 CREATE TABLE provider_subscription_plans(id uuid PRIMARY KEY,code text UNIQUE,amount_ngn numeric,badge_tier text,listing_limit int);
 CREATE TABLE provider_subscriptions(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),provider_id uuid NOT NULL,plan_id uuid NOT NULL,status text NOT NULL,tx_ref text NOT NULL UNIQUE,customer_email text NOT NULL,
  starts_at timestamptz,current_period_end timestamptz,expected_amount_ngn numeric NOT NULL,billing_mode text NOT NULL DEFAULT 'recurring',duration_months int NOT NULL DEFAULT 1,
  billing_provider text NOT NULL DEFAULT 'flutterwave' CONSTRAINT provider_subscriptions_billing_provider_check CHECK(billing_provider IN('flutterwave','google_play')),created_at timestamptz DEFAULT now());
 CREATE TABLE provider_subscription_payments(subscription_id uuid,currency_code text,amount numeric);
 INSERT INTO provider_subscription_plans VALUES (gen_random_uuid(),'provider-monthly',1000,'bronze',3),(gen_random_uuid(),'provider-business',5000,'gold',25),(gen_random_uuid(),'provider-diamond',10000,'diamond',60);`)
	user := func() string {
		id := uuid.NewString()
		must(`INSERT INTO users(id,email) VALUES($1,$2)`, id, id+"@example.test")
		return id
	}
	shop := func(status string) string {
		id := uuid.NewString()
		must(`INSERT INTO provider_organizations(id,owner_user_id,verification_status) VALUES($1,$2,$3)`, id, user(), status)
		return id
	}
	approvedFree, approvedPaid, pending := shop("approved"), shop("approved"), shop("pending")
	must(`INSERT INTO provider_subscriptions(id,provider_id,plan_id,status,tx_ref,customer_email,starts_at,current_period_end,expected_amount_ngn)
 SELECT '00000000-0000-0000-0000-000000000001',$1,id,'active','paid-1','a@example.test',now()-interval '1 day',now()+interval '20 days',1000 FROM provider_subscription_plans WHERE code='provider-monthly';`, approvedPaid)
	must(`INSERT INTO provider_subscription_payments VALUES('00000000-0000-0000-0000-000000000001','NGN',1000)`)

	raw, err := os.ReadFile("../../migrations/137_provider_free_month.sql")
	if err != nil {
		t.Fatal(err)
	}
	must(string(raw))
	identity := func(provider string) (bool, string, int) {
		t.Helper()
		var paid bool
		var tier string
		var limit int
		if err := db.QueryRow(ctx, `SELECT paid_active,badge_tier,listing_limit FROM provider_public_identity WHERE provider_id=$1`, provider).Scan(&paid, &tier, &limit); err != nil {
			t.Fatal(err)
		}
		return paid, tier, limit
	}
	freeRows := func(provider string) int {
		var n int
		_ = db.QueryRow(ctx, `SELECT count(*) FROM provider_subscriptions WHERE provider_id=$1 AND billing_provider='free_month'`, provider).Scan(&n)
		return n
	}
	if paid, tier, limit := identity(approvedFree); !paid || tier != "gold" || limit != 25 || freeRows(approvedFree) != 1 {
		t.Fatal("approved business without a plan should get Gold free", paid, tier, limit)
	}
	if paid, tier, _ := identity(approvedPaid); !paid || tier != "bronze" || freeRows(approvedPaid) != 0 {
		t.Fatal("a paying business keeps its plan and gets no free month", paid, tier)
	}
	if paid, _, _ := identity(pending); paid || freeRows(pending) != 0 {
		t.Fatal("no free month before approval")
	}
	var payments int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM provider_subscription_payments`).Scan(&payments)
	if payments != 1 {
		t.Fatal("a free month must never create a payment", payments)
	}

	// Approval starts the month; approving again never gives a second one.
	must(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, pending)
	if paid, tier, _ := identity(pending); !paid || tier != "gold" || freeRows(pending) != 1 {
		t.Fatal("approval should start the free month", paid, tier)
	}
	must(`UPDATE provider_organizations SET verification_status='suspended' WHERE id=$1`, pending)
	must(`UPDATE provider_subscriptions SET current_period_end=now()-interval '1 minute' WHERE provider_id=$1`, pending)
	must(`UPDATE provider_organizations SET verification_status='approved' WHERE id=$1`, pending)
	if paid, tier, limit := identity(pending); paid || tier != "" || limit != 1 || freeRows(pending) != 1 {
		t.Fatal("the free month is once only and ends on the Free plan", paid, tier, limit)
	}

	// Paying during the free month: the paid plan is what customers see.
	must(`INSERT INTO provider_subscriptions(id,provider_id,plan_id,status,tx_ref,customer_email,starts_at,current_period_end,expected_amount_ngn,billing_provider)
 SELECT '00000000-0000-0000-0000-000000000002',$1,id,'active','paid-2','b@example.test',now(),now()+interval '1 month',10000,'google_play' FROM provider_subscription_plans WHERE code='provider-diamond';`, approvedFree)
	must(`INSERT INTO provider_subscription_payments VALUES('00000000-0000-0000-0000-000000000002','NGN',10000)`)
	if paid, tier, _ := identity(approvedFree); !paid || tier != "diamond" {
		t.Fatal("a paid plan wins over the free month", paid, tier)
	}
}
