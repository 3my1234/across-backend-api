package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"across/backend/internal/config"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

var r2TestConfig = config.Config{CloudflareAccountID: "0123456789abcdef0123456789abcdef", R2AccessKeyID: "synthetic-key", R2SecretAccessKey: "synthetic-secret", R2UploadBucket: "atl-uploads", R2VideoBucket: "atl-videos", R2VideoPublicBase: "https://videos.example.test"}

func videoStorageDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// launchTestDB already includes migration 150 through durableVideoDB.
	return launchTestDB(t)
}

func videoStorageCall(t *testing.T, v *VideoStorageController, method, path, body string) (int, map[string]any) {
	t.Helper()
	app := fiber.New()
	admin := uuid.NewString()
	app.Use(func(c *fiber.Ctx) error { c.Locals("admin_id", admin); return c.Next() })
	app.Get("/storage", v.Status)
	app.Put("/storage", v.Set)
	app.Get("/unused", v.Unused)
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(response.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	if response.StatusCode >= 400 {
		out["message"] = string(raw)
	}
	return response.StatusCode, out
}

func TestVideoStorageSwitchStartsOnStreamAndTrialsNamedAccounts(t *testing.T) {
	db := videoStorageDB(t)
	ctx := context.Background()
	user, _, _ := tierProvider(t, db, "provider-business")
	other, _, _ := tierProvider(t, db, "provider-business")
	safetyExec(t, db, `UPDATE users SET email='trial@example.test' WHERE id=$1`, user)
	both := []string{"resumable", "put"}
	if useR2(ctx, db, r2TestConfig, user, both) {
		t.Fatal("R2 must start switched off")
	}

	unready := NewVideoStorageController(db, config.Config{})
	if code, out := videoStorageCall(t, unready, "PUT", "/storage", `{"video_backend":"r2","unused_video_days":30}`); code != 422 || !strings.Contains(out["message"].(string), "not set up") {
		t.Fatalf("R2 without keys must be refused: %d %v", code, out)
	}
	if code, out := videoStorageCall(t, unready, "GET", "/storage", ""); code != 200 || out["r2_ready"] != false || out["video_backend"] != "stream" {
		t.Fatalf("status: %d %v", code, out)
	}

	v := NewVideoStorageController(db, r2TestConfig)
	if code, out := videoStorageCall(t, v, "PUT", "/storage", `{"video_backend":"stream","trial_emails":["nobody@example.test"],"unused_video_days":30}`); code != 422 || !strings.Contains(out["message"].(string), "nobody@example.test") {
		t.Fatalf("unknown trial email must be named: %d %v", code, out)
	}
	code, out := videoStorageCall(t, v, "PUT", "/storage", `{"video_backend":"stream","trial_emails":[" Trial@Example.test "],"unused_video_days":30}`)
	if code != 200 || out["r2_ready"] != true || len(out["trial"].([]any)) != 1 {
		t.Fatalf("trial: %d %v", code, out)
	}
	if !useR2(ctx, db, r2TestConfig, user, both) || useR2(ctx, db, r2TestConfig, other, both) {
		t.Fatal("only the trial account goes to R2 while the switch is on Stream")
	}
	if useR2(ctx, db, r2TestConfig, user, []string{"resumable"}) || useR2(ctx, db, config.Config{}, user, both) {
		t.Fatal("older apps and servers without R2 keys stay on Stream")
	}
	if code, _ = videoStorageCall(t, v, "PUT", "/storage", `{"video_backend":"r2","unused_video_days":30}`); code != 200 || !useR2(ctx, db, r2TestConfig, other, both) {
		t.Fatal("switching to R2 sends everyone's new videos there")
	}

	if code, out = videoStorageCall(t, v, "PUT", "/storage", `{"video_backend":"r2","unused_video_days":30,"unused_video_delete":true}`); code != 422 || !strings.Contains(out["message"].(string), "DELETE UNUSED") {
		t.Fatalf("deletion needs the typed confirmation: %d %v", code, out)
	}
	if code, out = videoStorageCall(t, v, "PUT", "/storage", `{"video_backend":"r2","unused_video_days":30,"unused_video_delete":true,"confirm":"DELETE UNUSED"}`); code != 200 || out["unused_video_delete"] != true {
		t.Fatalf("deletion on: %d %v", code, out)
	}
	var audits int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM admin_audit_logs WHERE action='video_storage_changed'`).Scan(&audits); err != nil || audits != 3 {
		t.Fatalf("every saved change is audited: %d %v", audits, err)
	}
	if code, _ = videoStorageCall(t, v, "PUT", "/storage", `{"video_backend":"r2","unused_video_days":3}`); code != 422 {
		t.Fatal("fewer than 7 days must be refused")
	}
}

func TestUnusedVideosAreMarkedReportedAndQueued(t *testing.T) {
	db := videoStorageDB(t)
	ctx := context.Background()
	_, provider, _ := tierProvider(t, db, "provider-business")
	key := r2KeyPrefix + provider + "/" + uuid.NewString()
	link := "https://videos.example.test/v/" + provider + "/x/master.m3u8"
	safetyExec(t, db, `INSERT INTO provider_video_uploads(key,provider_id,asset_id,size_bytes,state,processing_mode,url,thumbnail_url,duration_seconds) VALUES($1,$2,$3,1000,'complete','background',$4,$5,20)`, key, provider, uuid.NewString(), link, strings.Replace(link, "master.m3u8", "poster.jpg", 1))
	if err := RunUnusedVideoMark(ctx, db); err != nil {
		t.Fatal(err)
	}
	var marked bool
	if err := db.QueryRow(ctx, `SELECT unused_since IS NOT NULL FROM provider_video_uploads WHERE key=$1`, key).Scan(&marked); err != nil || !marked {
		t.Fatal("a video no listing uses must be marked", err)
	}
	v := NewVideoStorageController(db, r2TestConfig)
	_, out := videoStorageCall(t, v, "GET", "/unused", "")
	videos := out["videos"].([]any)
	if len(videos) != 1 || videos[0].(map[string]any)["due"] != false || videos[0].(map[string]any)["storage"] != "r2" {
		t.Fatalf("a newly unused video is listed but not yet due: %v", out)
	}
	safetyExec(t, db, `UPDATE provider_video_uploads SET unused_since=now()-interval '31 days' WHERE key=$1`, key)
	_, out = videoStorageCall(t, v, "GET", "/unused", "")
	if out["videos"].([]any)[0].(map[string]any)["due"] != true {
		t.Fatal("after 30 days unused it is due")
	}
	// Nothing is deleted while deletion is off: the cleanup query finds nothing to remove.
	var due int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM provider_video_uploads u CROSS JOIN provider_video_launch_policy pol WHERE pol.singleton AND `+unusedVideoDue).Scan(&due); err != nil || due != 0 {
		t.Fatalf("report only by default: %d %v", due, err)
	}
	safetyExec(t, db, `UPDATE provider_video_launch_policy SET unused_video_delete=true`)
	if err := db.QueryRow(ctx, `SELECT count(*) FROM provider_video_uploads u CROSS JOIN provider_video_launch_policy pol WHERE pol.singleton AND `+unusedVideoDue).Scan(&due); err != nil || due != 1 {
		t.Fatalf("due once deletion is on: %d %v", due, err)
	}

	// A received upload joins the conversion queue, but waits while uploads are paused.
	// Without a video allowance it is refused.
	refused := r2KeyPrefix + provider + "/" + uuid.NewString()
	safetyExec(t, db, `INSERT INTO provider_video_uploads(key,provider_id,asset_id,size_bytes,state,processing_mode,expires_at) VALUES($1,$2,$3,1000,'pending','background',now()+interval '2 hours')`, refused, provider, uuid.NewString())
	var allowed bool
	_ = db.QueryRow(ctx, `SELECT COALESCE((provider_current_benefits($1::uuid)->>'max_videos')::int>0,false)`, provider).Scan(&allowed)
	if allowed {
		t.Fatal("test expects a business without videos before the launch")
	}
	if err := queueR2Video(ctx, db, provider, refused); err != nil {
		t.Fatal(err)
	}
	var code string
	_ = db.QueryRow(ctx, `SELECT state||':'||COALESCE(error_code,'') FROM provider_video_uploads WHERE key=$1`, refused).Scan(&code)
	if code != "failed:allowance_changed" {
		t.Fatalf("no allowance must fail clearly: %s", code)
	}
	safetyExec(t, db, `UPDATE launch_program SET enabled=true,starts_at=now()-interval '1 minute'`)
	pending := r2KeyPrefix + provider + "/" + uuid.NewString()
	safetyExec(t, db, `INSERT INTO provider_video_uploads(key,provider_id,asset_id,size_bytes,state,processing_mode,expires_at) VALUES($1,$2,$3,1000,'pending','background',now()+interval '2 hours')`, pending, provider, uuid.NewString())
	safetyExec(t, db, `UPDATE provider_video_launch_policy SET uploads_paused=true`)
	if err := queueR2Video(ctx, db, provider, pending); err != nil {
		t.Fatal(err)
	}
	var state string
	_ = db.QueryRow(ctx, `SELECT state FROM provider_video_uploads WHERE key=$1`, pending).Scan(&state)
	if state != "pending" {
		t.Fatalf("paused uploads wait: %s", state)
	}
	safetyExec(t, db, `UPDATE provider_video_launch_policy SET uploads_paused=false`)
	if err := queueR2Video(ctx, db, provider, pending); err != nil {
		t.Fatal(err)
	}
	_ = db.QueryRow(ctx, `SELECT state FROM provider_video_uploads WHERE key=$1`, pending).Scan(&state)
	if state != "queued" {
		t.Fatalf("received upload must be queued: %s", state)
	}
	job, found, err := claimVideoMediaJob(ctx, db)
	if err != nil || !found || job.key != pending {
		t.Fatalf("the media worker must pick it up: %v %v %v", job, found, err)
	}
}
