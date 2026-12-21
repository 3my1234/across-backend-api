package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"across/backend/internal/config"
	"across/backend/internal/traffic"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The plan tables as they stand in production, then the real migration 149.
func launchTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := durableVideoDB(t, "129_tier_video_allowances.sql")
	safetyExec(t, db, `ALTER TABLE users ADD COLUMN IF NOT EXISTS email text;
 CREATE TABLE IF NOT EXISTS user_safety_holds(user_id uuid PRIMARY KEY,cleared_at timestamptz);
 ALTER TABLE provider_subscriptions ALTER COLUMN id SET DEFAULT gen_random_uuid(),ADD COLUMN tx_ref text UNIQUE,ADD COLUMN customer_email text,ADD COLUMN expected_amount_ngn numeric,
  ADD COLUMN billing_mode text,ADD COLUMN duration_months int,ADD COLUMN billing_provider text DEFAULT 'flutterwave';
 CREATE TABLE provider_jobs(provider_id uuid,status text,deadline timestamptz);
 CREATE FUNCTION provider_active_job_limit(provider uuid) RETURNS integer LANGUAGE sql STABLE AS 'SELECT 1';
 ALTER FUNCTION provider_current_benefits(uuid) RENAME TO provider_current_benefits_before_jobs;
 CREATE FUNCTION provider_current_benefits(provider uuid) RETURNS jsonb LANGUAGE sql STABLE AS 'SELECT provider_current_benefits_before_jobs(provider)';
 CREATE TABLE IF NOT EXISTS admin_audit_logs(actor_id uuid,action text,entity_type text,metadata jsonb);
 CREATE TABLE launch_waitlist(email text PRIMARY KEY,full_name text,source text,consent_version text,approved boolean DEFAULT false)`)
	raw, err := os.ReadFile("../../migrations/149_free_launch.sql")
	if err != nil {
		t.Fatal(err)
	}
	safetyExec(t, db, string(raw))
	t.Cleanup(func() { traffic.Set(traffic.Snapshot{Slowdown: 1, VideoMode: "auto"}) })
	return db
}

func launchPolicy(t *testing.T, db *pgxpool.Pool, provider string) providerPostPolicy {
	t.Helper()
	p, err := (&ProviderMarketplaceController{db: db}).postPolicy(context.Background(), provider)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func launchIdentity(t *testing.T, db *pgxpool.Pool, provider string) (paid bool, tier string, limit int) {
	t.Helper()
	if err := db.QueryRow(context.Background(), `SELECT paid_active,badge_tier,listing_limit FROM provider_public_identity WHERE provider_id=$1`, provider).Scan(&paid, &tier, &limit); err != nil {
		t.Fatal(err)
	}
	return
}

func TestFreeLaunchSwitchForEveryApprovedBusiness(t *testing.T) {
	db := launchTestDB(t)
	ctx := context.Background()
	_, free, _ := tierProvider(t, db, "")
	_, bronze, _ := tierProvider(t, db, "provider-monthly")
	_, gold, _ := tierProvider(t, db, "provider-business")
	_, diamond, _ := tierProvider(t, db, "provider-diamond")
	_, pending, _ := tierProvider(t, db, "")
	safetyExec(t, db, `UPDATE provider_organizations SET verification_status='pending' WHERE id=$1`, pending)
	before := map[string]providerPostPolicy{}
	for _, id := range []string{free, bronze, gold, diamond, pending} {
		before[id] = launchPolicy(t, db, id)
	}
	if paid, _, limit := launchIdentity(t, db, free); paid || limit != 1 || before[free].Posts != 1 || before[free].FreeLaunch {
		t.Fatal("the launch must arrive switched off", paid, limit, before[free])
	}

	safetyExec(t, db, `UPDATE launch_program SET enabled=true,starts_at=now()-interval '1 minute'`)
	if paid, tier, limit := launchIdentity(t, db, free); !paid || tier != "" || limit != 10 {
		t.Fatal("approved business during launch", paid, tier, limit)
	}
	if p := launchPolicy(t, db, free); p.Posts != 10 || p.Images != 5 || p.Videos != 2 || p.VideoSeconds != 60 || p.ProviderVideos != 10 || p.DailyVideos != 2 || p.Rooms != 5 || !p.TownHall || !p.Search || !p.FreeLaunch {
		t.Fatalf("free launch limits %+v", p)
	}
	if p := launchPolicy(t, db, bronze); p.Posts != 10 || p.Images != 5 || p.Videos != 2 || p.VideoSeconds != 60 {
		t.Fatalf("a paying Bronze business must not get less than a free one: %+v", p)
	}
	if _, tier, _ := launchIdentity(t, db, bronze); tier != "bronze" {
		t.Fatal("paid badge lost", tier)
	}
	if p := launchPolicy(t, db, diamond); p.Posts != 60 || p.Images != 12 || p.Videos != before[diamond].Videos || p.VideoSeconds != 180 || p.ProviderVideos != 20 || p.Rooms != 10 {
		t.Fatalf("Diamond must keep everything it paid for: %+v", p)
	}
	if paid, _, limit := launchIdentity(t, db, pending); paid || limit != 1 {
		t.Fatal("an unapproved business must not go public", paid, limit)
	}
	if p := launchPolicy(t, db, pending); p.Posts != 10 || p.Images != 5 || p.Videos != 0 || p.Rooms != 0 {
		t.Fatalf("a waiting business may only prepare listings: %+v", p)
	}

	// The end date alone puts everyone back exactly where they were.
	safetyExec(t, db, `UPDATE launch_program SET ends_at=now()-interval '1 second'`)
	for id, want := range before {
		if got := launchPolicy(t, db, id); got != want {
			t.Fatalf("after the launch: got %+v want %+v", got, want)
		}
	}
	if paid, _, limit := launchIdentity(t, db, free); paid || limit != 1 {
		t.Fatal("free access must end with the launch", paid, limit)
	}
	var rows int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM provider_subscriptions WHERE provider_id=$1`, free).Scan(&rows)
	if rows != 0 {
		t.Fatal("the launch must not write subscriptions")
	}
}

func TestFreeLaunchListingPictureAndVideoLimits(t *testing.T) {
	db := launchTestDB(t)
	ctx := context.Background()
	safetyExec(t, db, `UPDATE launch_program SET enabled=true,starts_at=now()-interval '1 minute'`)
	_, provider, _ := tierProvider(t, db, "")
	pictures := func(n int) []string {
		out := []string{}
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("https://fixture.test/%d.jpg", i))
		}
		return out
	}
	video := func(n, seconds int) string {
		url := fmt.Sprintf("https://fixture.test/v%d.mp4", n)
		safetyExec(t, db, `INSERT INTO provider_post_video_assets(url,provider_id,duration_seconds,size_bytes) VALUES($1,$2,$3,100)`, url, provider, seconds)
		return url
	}
	add := func(images int, videos ...string) (string, error) {
		id := uuid.NewString()
		raw, _ := json.Marshal(append([]string{}, videos...))
		_, err := db.Exec(ctx, `INSERT INTO products(id,provider_id,moderation_status,image_urls,factory_details) VALUES($1,$2,'draft',$3,jsonb_build_object('video_urls',$4::jsonb))`, id, provider, pictures(images), string(raw))
		return id, err
	}
	want := func(err error, text string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), text) {
			t.Fatalf("want %q, got %v", text, err)
		}
	}
	_, err := add(6)
	want(err, "at most 5 image")
	_, err = add(1, video(100, 61))
	want(err, "verified videos")
	_, err = add(1, video(101, 60), video(102, 60), video(103, 60))
	want(err, "at most 2 video")
	ids := []string{}
	for i := 0; i < 5; i++ {
		id, e := add(5, video(i*2, 60), video(i*2+1, 60))
		if e != nil {
			t.Fatal(e)
		}
		ids = append(ids, id)
	}
	_, err = add(1, video(50, 30))
	want(err, "10 live videos")
	// Replacing an old video is how the eleventh gets in.
	safetyExec(t, db, `UPDATE products SET factory_details='{"video_urls":[]}' WHERE id=$1`, ids[0])
	if _, err = add(1, "https://fixture.test/v50.mp4"); err != nil {
		t.Fatal("after removing an old video", err)
	}
	for i := 0; i < 4; i++ {
		if _, err = add(1); err != nil {
			t.Fatal(i, err)
		}
	}
	_, err = add(1)
	want(err, "limit has been reached")

	// When the launch ends nothing is deleted; editing what exists still works.
	safetyExec(t, db, `UPDATE launch_program SET enabled=false`)
	safetyExec(t, db, `UPDATE products SET title='Still mine' WHERE id=$1`, ids[1])
	var kept int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM products WHERE provider_id=$1`, provider).Scan(&kept)
	if kept != 10 {
		t.Fatal("listings lost", kept)
	}
}

func TestFreeLaunchTwoVideosADay(t *testing.T) {
	db := launchTestDB(t)
	ctx := context.Background()
	safetyExec(t, db, `UPDATE launch_program SET enabled=true,starts_at=now()-interval '1 minute'`)
	_, provider, _ := tierProvider(t, db, "")
	m := &ProviderMarketplaceController{db: db}
	// A failed upload on a bad network must not use up the day.
	for i, state := range []string{"failed", "complete"} {
		if err := m.reserveProviderVideo(ctx, provider, fmt.Sprintf("k%d", i), 100); err != nil {
			t.Fatal(err)
		}
		safetyExec(t, db, `UPDATE provider_video_uploads SET state=$2,url='https://fixture.test/'||key,duration_seconds=30 WHERE key=$1`, fmt.Sprintf("k%d", i), state)
	}
	if err := m.reserveStreamVideo(ctx, provider); err != nil {
		t.Fatal("one finished video leaves one more today", err)
	}
	if err := m.reserveProviderVideo(ctx, provider, "k2", 100); err != nil {
		t.Fatal(err)
	}
	safetyExec(t, db, `UPDATE provider_video_uploads SET state='complete',url='https://fixture.test/k2',duration_seconds=30 WHERE key='k2'`)
	for _, err := range []error{m.reserveProviderVideo(ctx, provider, "k3", 100), m.reserveStreamVideo(ctx, provider)} {
		if err == nil || !strings.Contains(err.Error(), "2 videos a day") {
			t.Fatal("third video today", err)
		}
	}
	// The phone is told before it shrinks a video, with the exact time of the next slot.
	used, next, err := videoDailyUsage(ctx, db, provider)
	var oldest time.Time
	_ = db.QueryRow(ctx, `SELECT min(created_at) FROM provider_video_uploads WHERE state='complete'`).Scan(&oldest)
	if err != nil || used != 2 || !next.Equal(oldest.Add(24*time.Hour)) {
		t.Fatal("daily usage", err, used, next, oldest)
	}
	if err := m.reserveStreamVideo(ctx, provider); err == nil || !strings.Contains(err.Error(), "You can add the next one tomorrow at ") && !strings.Contains(err.Error(), "You can add the next one today at ") {
		t.Fatal("the limit names the time, not just tomorrow", err)
	}
	safetyExec(t, db, `UPDATE provider_video_uploads SET created_at=now()-interval '25 hours'`)
	if err := m.reserveStreamVideo(ctx, provider); err != nil {
		t.Fatal("the next day", err)
	}
}

func TestFreeLaunchPausesNewFreeMonthsAndOpensTownHall(t *testing.T) {
	db := launchTestDB(t)
	ctx := context.Background()
	_, provider, _ := tierProvider(t, db, "")
	months := func() (n int) {
		_ = db.QueryRow(ctx, `SELECT count(*) FROM provider_subscriptions WHERE provider_id=$1`, provider).Scan(&n)
		return
	}
	hall := func() error {
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		return paidHallProvider(ctx, tx, provider)
	}
	if hall() == nil {
		t.Fatal("Town Hall needs a plan outside the launch")
	}
	safetyExec(t, db, `UPDATE launch_program SET enabled=true,starts_at=now()-interval '1 minute'`)
	safetyExec(t, db, `SELECT grant_provider_free_month($1)`, provider)
	if months() != 0 {
		t.Fatal("free Gold month spent during the free launch")
	}
	if err := hall(); err != nil {
		t.Fatal("Town Hall during launch", err)
	}
	safetyExec(t, db, `UPDATE launch_program SET enabled=false`)
	safetyExec(t, db, `SELECT grant_provider_free_month($1)`, provider)
	if months() != 1 {
		t.Fatal("free Gold month after the launch")
	}
}

func TestLaunchAdminSwitch(t *testing.T) {
	db := launchTestDB(t)
	ctx := context.Background()
	admin := uuid.NewString()
	l := NewLaunchController(db)
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error { c.Locals("admin_id", admin); return c.Next() })
	app.Get("/launch", l.Status)
	app.Put("/launch", l.SetLaunch)
	app.Put("/load", l.SetLoad)
	app.Get("/features", Features(false))
	m := &ProviderMarketplaceController{db: db}
	app.Post("/checkout", m.SubscriptionCheckout)
	call := func(method, path, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s %s: %d %s", method, path, body, res.StatusCode, raw)
		}
		return string(raw)
	}
	call("PUT", "/launch", `{"action":"schedule_end","ends_at":"2099-01-01T00:00:00Z"}`, 409)
	if body := call("PUT", "/launch", `{"action":"start"}`, 200); !strings.Contains(body, `"active": true`) {
		t.Fatal(body)
	}
	if body := call("GET", "/features", "", 200); !strings.Contains(body, `"post_limit":10`) || !strings.Contains(body, `"slowdown":1`) || !strings.Contains(body, `"videos":"auto"`) {
		t.Fatal("features", body)
	}
	if body := call("POST", "/checkout", `{}`, 409); !strings.Contains(body, "nothing to pay") {
		t.Fatal(body)
	}
	soon, _ := json.Marshal(time.Now().Add(29 * 24 * time.Hour))
	call("PUT", "/launch", `{"action":"schedule_end","ends_at":`+string(soon)+`}`, 422)
	later, _ := json.Marshal(time.Now().Add(31 * 24 * time.Hour))
	call("PUT", "/launch", `{"action":"schedule_end","ends_at":`+string(later)+`}`, 200)
	if !traffic.Now().Launch.CheckoutPaused(time.Now()) || traffic.Now().Launch.CheckoutPaused(time.Now().Add(25*24*time.Hour)) {
		t.Fatal("plans open for choosing in the last week only")
	}
	call("PUT", "/launch", `{"action":"end_now"}`, 422)
	call("PUT", "/launch", `{"action":"limits","post_limit":10,"max_images":5,"videos_per_listing":2,"max_provider_videos":10,"video_seconds":600,"daily_videos":2,"town_hall_rooms":5}`, 422)
	call("PUT", "/launch", `{"action":"end_now","confirm":"END NOW"}`, 200)
	if traffic.Now().Launch.Active || call("GET", "/features", "", 200) == "" {
		t.Fatal("launch must be off at once")
	}
	call("PUT", "/load", `{"capacity_rps":120,"slowdown":3,"queue_enabled":true,"monthly_video_minutes":50000}`, 422)
	call("PUT", "/load", `{"capacity_rps":200,"slowdown":4,"queue_enabled":true,"monthly_video_minutes":50000}`, 200)
	if traffic.Now().Slowdown != 4 {
		t.Fatal("manual slowdown", traffic.Now().Slowdown)
	}
	var audits int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM admin_audit_logs WHERE actor_id=$1`, admin).Scan(&audits)
	if audits != 4 {
		t.Fatal("every change must be recorded", audits)
	}
}

func TestSignupWaitingLineOnlyWhenFull(t *testing.T) {
	db := signupEndpointFixture(t)
	ctx := context.Background()
	safetyExec(t, db, `UPDATE signup_policy SET mode='open'; ALTER TABLE launch_waitlist ADD COLUMN full_name text,ADD COLUMN source text,ADD COLUMN consent_version text`)
	app := fiber.New()
	app.Post("/signup", NewAuthController(db, config.Config{}).Signup)
	t.Cleanup(func() { traffic.Set(traffic.Snapshot{Slowdown: 1, VideoMode: "auto"}) })
	signup := func(email string) (int, string) {
		req := httptest.NewRequest("POST", "/signup", strings.NewReader(fmt.Sprintf(`{"full_name":"Test User","email":%q,"password":"ValidPass!23"}`, email)))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	traffic.Set(traffic.Snapshot{Slowdown: 4, VideoMode: "auto", QueueActive: true})
	if code, body := signup("new@example.invalid"); code != 403 || !strings.Contains(body, "in line") {
		t.Fatal(code, body)
	}
	var source string
	if err := db.QueryRow(ctx, `SELECT source FROM launch_waitlist WHERE email='new@example.invalid'`).Scan(&source); err != nil || source != "busy_queue" {
		t.Fatal("place in line not saved", err, source)
	}
	if code, body := signup("approved@example.invalid"); code != 202 {
		t.Fatal("people we let in from the line", code, body)
	}
	traffic.Set(traffic.Snapshot{Slowdown: 1, VideoMode: "auto"})
	if code, body := signup("new@example.invalid"); code != 202 {
		t.Fatal("room again", code, body)
	}
}

func TestLaunchAccessForInstalledApps(t *testing.T) {
	now := time.Now()
	past, later := now.Add(-time.Hour), now.Add(40*24*time.Hour)
	on := traffic.Launch{Active: true}
	for name, got := range map[string]*time.Time{
		"launch off":       launchAccess(traffic.Launch{}, true, "none", nil, now),
		"not approved":     launchAccess(on, false, "none", nil, now),
		"has its own plan": launchAccess(on, true, "active", &later, now),
	} {
		if got != nil {
			t.Error(name, got)
		}
	}
	if until := launchAccess(on, true, "active", &past, now); until == nil || !until.Equal(now.Add(launchNotice)) {
		t.Error("an ended plan falls back to the free launch", until)
	}
	if until := launchAccess(traffic.Launch{Active: true, EndsAt: &later}, true, "none", nil, now); until == nil || !until.Equal(later) {
		t.Error("a planned end date is shown", until)
	}
}

// Video length by plan (owner, 21 Dec 2026): Free/Bronze 60 s, Silver 90 s, Gold 2 min,
// Diamond 3 min, during the free launch and after it.
func TestVideoLengthByPlan(t *testing.T) {
	db := launchTestDB(t)
	raw, err := os.ReadFile("../../migrations/152_video_length_tiers.sql")
	if err != nil {
		t.Fatal(err)
	}
	safetyExec(t, db, string(raw))
	safetyExec(t, db, string(raw)) // running it again changes nothing
	safetyExec(t, db, `UPDATE provider_video_launch_policy SET gold_max_seconds=120,diamond_max_seconds=180`)
	plans := map[string]int{"": 60, "provider-monthly": 60, "provider-growth": 90, "provider-business": 120, "provider-diamond": 180}
	ids := map[string]string{}
	for plan := range plans {
		_, ids[plan], _ = tierProvider(t, db, plan)
	}
	safetyExec(t, db, `UPDATE launch_program SET enabled=true,starts_at=now()-interval '1 minute'`)
	for plan, want := range plans {
		_, tier, _ := launchIdentity(t, db, ids[plan])
		if p := launchPolicy(t, db, ids[plan]); p.VideoSeconds != want || p.Videos == 0 {
			t.Fatalf("free launch, plan %q (%s): %d seconds, %d videos; want %d", plan, tier, p.VideoSeconds, p.Videos, want)
		}
	}
	var silver, bronze int
	if err = db.QueryRow(context.Background(), `SELECT (provider_tier_benefits('silver')->>'max_video_seconds')::int,(provider_tier_benefits('bronze')->>'max_video_seconds')::int`).Scan(&silver, &bronze); err != nil || silver != 90 || bronze != 60 {
		t.Fatal("plan pages show Silver 90 s and Bronze 60 s", err, silver, bronze)
	}
}

func TestLagosWhen(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) // 11:00 in Lagos
	for at, want := range map[time.Time]string{
		time.Date(2026, 12, 21, 15, 7, 0, 0, time.UTC): "today at 4:07 pm",
		time.Date(2026, 12, 22, 8, 30, 0, 0, time.UTC):  "tomorrow at 9:30 am",
		time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC):  "on Wed 23 Dec at 9:30 am",
	} {
		if got := lagosWhen(at, now); got != want {
			t.Fatalf("%v: %q, want %q", at, got, want)
		}
	}
	if got := videoDailyLimitMessage(2, time.Time{}); got != "You can add 2 videos a day. Please try again later." {
		t.Fatal(got)
	}
}
