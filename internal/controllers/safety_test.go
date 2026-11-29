package controllers

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"across/backend/internal/middleware"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

type fakeSafetyAssistant struct {
	calls int
	last  safetyInput
	fail  bool
}

func (f *fakeSafetyAssistant) Check(_ context.Context, input safetyInput) (safetyResult, error) {
	f.calls++
	f.last = input
	if f.fail {
		return safetyResult{}, errors.New("down")
	}
	return cleanSafetyResult(safetyResult{Level: "safe", Summary: "Asks for payment first.", WarningSigns: []string{"Pay before seeing", " ", "a", "b", "c", "d", "e"}}), nil
}

func TestHeldAccountMayOnlyReadAndAskForHelp(t *testing.T) {
	for _, ok := range [][2]string{{"GET", "/api/v1/marketplace/conversations"}, {"POST", "/api/v1/support/tickets"}, {"POST", "/api/v1/safety/reports"}, {"PATCH", "/api/v1/notifications/read-all"}, {"POST", "/api/v1/marketplace/conversations/x/read"}, {"POST", "/api/v1/auth/logout"}} {
		if !middleware.HeldAccountMayUse(ok[0], ok[1]) {
			t.Fatal("a held account must still be able to", ok)
		}
	}
	for _, blocked := range [][2]string{{"POST", "/api/v1/marketplace/conversations/x/messages"}, {"POST", "/api/v1/chat/conversations/x/messages"}, {"POST", "/api/v1/providers/me/listings"}, {"PATCH", "/api/v1/providers/me"}, {"POST", "/api/v1/supportx"}} {
		if middleware.HeldAccountMayUse(blocked[0], blocked[1]) {
			t.Fatal("a held account must not", blocked)
		}
	}
}

func TestSafetyResultNeverSaysSafe(t *testing.T) {
	r := cleanSafetyResult(safetyResult{Level: "safe", WarningSigns: []string{"1", "2", "3", "4", "5", "6"}})
	if r.Level != "none_found" || len(r.WarningSigns) != 5 || r.Note == "" {
		t.Fatal(r)
	}
	text := safetyUserText(safetyInput{Asker: "customer", Other: "business", Earlier: []chatLine{{mine: true, body: "Hi"}, {body: "Price is 5k"}}, Message: "Pay now"})
	if !strings.Contains(text, "You: Hi\nThem: Price is 5k") || !strings.Contains(text, "Message to check (sent by them): Pay now") || !strings.HasSuffix(text, "</chat>") {
		t.Fatal(text)
	}
}

// Reports from three different people the business replied to put it on hold; a report
// where the business never replied, a repeat report or a stranger's report does not.
func TestChatSafetyReportsHoldAndCheck(t *testing.T) {
	db := settlementTestDB(t)
	ctx := context.Background()
	must := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err, query[:min(len(query), 90)])
		}
	}
	must(`CREATE TABLE users(id uuid PRIMARY KEY,full_name text,email text,phone text,avatar_url text);
 CREATE TABLE provider_organizations(id uuid PRIMARY KEY,business_name text,logo_url text,owner_user_id uuid,is_active boolean DEFAULT true,verification_status text DEFAULT 'approved');
 CREATE TABLE provider_members(provider_id uuid,user_id uuid,role text,is_active boolean DEFAULT true);
 CREATE TABLE provider_listings(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),provider_id uuid,plan_slot int DEFAULT 1,status text,published_at timestamptz);
 CREATE TABLE products(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),provider_id uuid,plan_slot int DEFAULT 1,moderation_status text,published_at timestamptz);
 CREATE TABLE provider_subscription_plans(id uuid PRIMARY KEY,badge_tier text,listing_limit int);
 CREATE TABLE provider_subscriptions(id uuid PRIMARY KEY,provider_id uuid,plan_id uuid,status text,current_period_end timestamptz,starts_at timestamptz,created_at timestamptz DEFAULT now());
 CREATE TABLE provider_subscription_payments(subscription_id uuid,currency_code text,amount numeric);
 CREATE TABLE chat_rooms(id uuid PRIMARY KEY,kind text,owner_user_id uuid,direct_low uuid,direct_high uuid);
 CREATE TABLE chat_participants(room_id uuid,user_id uuid,state text DEFAULT 'active');
 CREATE TABLE chat_messages(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),room_id uuid,sender_user_id uuid,body text,media_keys text[] DEFAULT '{}',created_at timestamptz DEFAULT clock_timestamp())`)
	for _, name := range []string{"041_provider_conversations.sql", "134_chat_safety.sql"} {
		raw, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		must(string(raw))
	}
	must(`ALTER TABLE provider_conversation_messages ADD COLUMN media_keys text[] NOT NULL DEFAULT '{}';ALTER TABLE provider_conversations ALTER COLUMN listing_id DROP NOT NULL`)

	owner, staff, stranger := uuid.NewString(), uuid.NewString(), uuid.NewString()
	buyers := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	provider := uuid.NewString()
	must(`INSERT INTO users(id,full_name) VALUES($1,'Owner'),($2,'Staff'),($3,'Stranger')`, owner, staff, stranger)
	for _, b := range buyers {
		must(`INSERT INTO users(id,full_name) VALUES($1,'Buyer')`, b)
	}
	must(`INSERT INTO provider_organizations(id,business_name,owner_user_id) VALUES($1,'Shop',$2)`, provider, owner)
	must(`INSERT INTO provider_members VALUES($1,$2,'owner'),($1,$3,'staff')`, provider, owner, staff)
	chats := make([]string, len(buyers))
	replies := make([]string, len(buyers))
	for i, b := range buyers {
		chats[i] = uuid.NewString()
		must(`INSERT INTO provider_conversations(id,provider_id,user_id) VALUES($1,$2,$3)`, chats[i], provider, b)
		must(`INSERT INTO provider_conversation_messages(conversation_id,sender_type,sender_user_id,body) VALUES($1,'buyer',$2,'Is it available?')`, chats[i], b)
		if i != 3 { // the business never answered buyer 3
			replies[i] = uuid.NewString()
			must(`INSERT INTO provider_conversation_messages(id,conversation_id,sender_type,sender_user_id,body,created_at) VALUES($1,$2,'provider',$3,'Yes. Pay 50k first to this account',now()+interval '1 second')`, replies[i], chats[i], staff)
		}
	}
	verified := func() bool {
		var v bool
		if err := db.QueryRow(ctx, `SELECT verified FROM provider_public_identity WHERE provider_id=$1`, provider).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	held := func() bool {
		var h bool
		if err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM user_safety_holds WHERE user_id=$1 AND cleared_at IS NULL)`, owner).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	ai := &fakeSafetyAssistant{}
	s := &SafetyController{db: db, market: &ProviderMarketplaceController{db: db}, ai: ai, daily: 2}
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error { c.Locals("user_id", c.Get("Actor")); c.Locals("admin_id", ""); return c.Next() })
	app.Post("/report", s.Report)
	app.Post("/check", s.Check)
	app.Get("/status", s.Status)
	app.Post("/clear/:user_id", s.AdminClearHold)
	app.Get("/holds", s.AdminHolds)
	report := func(actor, chat string, want int) {
		t.Helper()
		communityCall(t, app, "POST", "/report", actor, `{"source":"marketplace","conversation_id":"`+chat+`","reason":"Asked me to pay first"}`, want)
	}

	if !verified() {
		t.Fatal("an approved business is visible before any report")
	}
	report(stranger, chats[0], 403)
	report(buyers[0], chats[0], 201)
	report(buyers[0], chats[0], 200) // the same person twice is still one person
	report(buyers[3], chats[3], 201) // never replied: does not count
	report(buyers[1], chats[1], 201)
	if held() {
		t.Fatal("two people are not enough")
	}
	report(buyers[2], chats[2], 201)
	if !held() || verified() {
		t.Fatal("three different people the business replied to must put it on hold and hide it")
	}
	if st := communityCall(t, app, "GET", "/status", owner, "", 200); st["held"] != true {
		t.Fatal(st)
	}
	if holds := communityCall(t, app, "GET", "/holds", "", "", 200); len(holds["items"].([]any)) != 1 {
		t.Fatal(holds)
	}
	communityCall(t, app, "POST", "/clear/"+owner, "", `{"note":"Checked, a misunderstanding"}`, 200)
	communityCall(t, app, "POST", "/clear/"+owner, "", `{}`, 404)
	if held() || !verified() {
		t.Fatal("clearing the hold makes the business visible again")
	}
	report(buyers[4], chats[4], 201)
	if held() {
		t.Fatal("reports from before the team cleared the account do not count again")
	}

	// The business can report a customer too.
	report(staff, chats[1], 201)
	communityCall(t, app, "POST", "/report", staff, `{"source":"marketplace","conversation_id":"`+chats[0]+`","reason":"Fake transfer screenshot"}`, 201)

	// The safety check: only messages others sent, cached, limited per day.
	check := func(actor, chat, message string, want int) map[string]any {
		t.Helper()
		return communityCall(t, app, "POST", "/check", actor, `{"source":"marketplace","conversation_id":"`+chat+`","message_id":"`+message+`"}`, want)
	}
	var buyerMessage string
	if err := db.QueryRow(ctx, `SELECT id FROM provider_conversation_messages WHERE conversation_id=$1 AND sender_type='buyer'`, chats[0]).Scan(&buyerMessage); err != nil {
		t.Fatal(err)
	}
	check(buyers[0], chats[0], buyerMessage, 422)
	check(stranger, chats[0], replies[0], 403)
	got := check(buyers[0], chats[0], replies[0], 200)
	if got["level"] != "none_found" || len(got["warning_signs"].([]any)) != 5 || ai.last.Asker != "customer" || ai.last.Other != "business" || len(ai.last.Earlier) != 1 || ai.last.Earlier[0].mine != true {
		t.Fatal(got, ai.last)
	}
	check(buyers[0], chats[0], replies[0], 200)
	if ai.calls != 1 {
		t.Fatal("the same message is not checked twice", ai.calls)
	}
	// A business on the free plan cannot use the check; a paid plan can.
	check(staff, chats[0], buyerMessage, 403)
	plan, sub := uuid.NewString(), uuid.NewString()
	must(`INSERT INTO provider_subscription_plans VALUES($1,'silver',10)`, plan)
	must(`INSERT INTO provider_subscriptions(id,provider_id,plan_id,status,current_period_end) VALUES($1,$2,$3,'active',now()+interval '30 days')`, sub, provider, plan)
	must(`INSERT INTO provider_subscription_payments VALUES($1,'NGN',2500)`, sub)
	// Staff see the buyer as "them" and their own team's messages as "you".
	check(staff, chats[0], buyerMessage, 200)
	if ai.last.Asker != "provider" {
		t.Fatal(ai.last)
	}
	check(staff, chats[1], replies[1], 422)
	var other string
	if err := db.QueryRow(ctx, `SELECT id FROM provider_conversation_messages WHERE conversation_id=$1 AND sender_type='buyer'`, chats[2]).Scan(&other); err != nil {
		t.Fatal(err)
	}
	s.daily = 1 // staff already used one check today
	check(staff, chats[2], other, 429)
	s.daily, s.total = 10, 2 // two checks already made today by everyone together
	check(staff, chats[2], other, 429)
	s.total = 300
	ai.fail = true
	check(staff, chats[2], other, 503)
	s.ai = nil
	check(staff, chats[2], other, 503)

	// Town Hall: check an offer and report the person who wrote that message.
	s.ai = &fakeSafetyAssistant{}
	hall, offer := uuid.NewString(), uuid.NewString()
	must(`INSERT INTO chat_rooms(id,kind,owner_user_id) VALUES($1,'town_hall',$2)`, hall, buyers[1])
	must(`INSERT INTO chat_participants(room_id,user_id) VALUES($1,$2),($1,$3)`, hall, buyers[1], staff)
	must(`INSERT INTO chat_messages(room_id,sender_user_id,body) VALUES($1,$2,'Need a generator')`, hall, buyers[1])
	must(`INSERT INTO chat_messages(id,room_id,sender_user_id,body,created_at) VALUES($1,$2,$3,'Pay 30k deposit to my personal account',clock_timestamp()+interval '1 second')`, offer, hall, staff)
	if got := communityCall(t, app, "POST", "/check", buyers[1], `{"source":"chat","conversation_id":"`+hall+`","message_id":"`+offer+`"}`, 200); got["level"] == nil {
		t.Fatal(got)
	}
	communityCall(t, app, "POST", "/check", stranger, `{"source":"chat","conversation_id":"`+hall+`","message_id":"`+offer+`"}`, 403)
	communityCall(t, app, "POST", "/report", buyers[1], `{"source":"chat","conversation_id":"`+hall+`","reason":"Deposit scam"}`, 422)
	communityCall(t, app, "POST", "/report", buyers[1], `{"source":"chat","conversation_id":"`+hall+`","message_id":"`+offer+`","reason":"Deposit scam"}`, 201)
	var hallCounts bool
	if err := db.QueryRow(ctx, `SELECT counts FROM user_reports WHERE reporter_user_id=$1 AND reported_user_id=$2 AND conversation_id=$3`, buyers[1], staff, hall).Scan(&hallCounts); err != nil || !hallCounts {
		t.Fatal("a Town Hall report names the person who wrote the message", err)
	}

	// One-to-one chats: the other person, counted only if they wrote.
	room := uuid.NewString()
	low, high := buyers[0], stranger
	if high < low {
		low, high = high, low
	}
	must(`INSERT INTO chat_rooms VALUES($1,'direct',$2,$3,$4)`, room, buyers[0], low, high)
	must(`INSERT INTO chat_participants(room_id,user_id) VALUES($1,$2),($1,$3)`, room, buyers[0], stranger)
	must(`INSERT INTO chat_messages(room_id,sender_user_id,body) VALUES($1,$2,'Send OTP')`, room, stranger)
	communityCall(t, app, "POST", "/report", buyers[0], `{"source":"chat","conversation_id":"`+room+`","reason":"Asked for OTP"}`, 201)
	var counts bool
	if err := db.QueryRow(ctx, `SELECT counts FROM user_reports WHERE reporter_user_id=$1 AND reported_user_id=$2`, buyers[0], stranger).Scan(&counts); err != nil || !counts {
		t.Fatal("direct chat report must name the other person", err)
	}
}
