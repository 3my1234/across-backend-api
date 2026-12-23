package controllers

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"across/backend/internal/services"

	"github.com/gofiber/fiber/v2"
)

// The worker and the registration backfill must use the same short window.
func TestPushBackfillWindowMatchesWorker(t *testing.T) {
	if pushBackfillWindowSQL != services.PushBackfillWindowSQL {
		t.Fatalf("registration window %q != worker window %q", pushBackfillWindowSQL, services.PushBackfillWindowSQL)
	}
	for path, window := range map[string]string{
		"notifications_controller.go": "now() - `+pushBackfillWindowSQL+`",
		filepath.Join("..", "services", "push_notifications.go"): "now() - `+PushBackfillWindowSQL+`",
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		if !strings.Contains(src, window) {
			t.Fatalf("%s: backfill must use the shared short window (a wide one re-sends old alerts after a reinstall)", path)
		}
		if !strings.Contains(src, "sent.status IN ('sent', 'delivered')") {
			t.Fatalf("%s: backfill must skip notifications already sent to another phone", path)
		}
	}
}

// Owner report 23 Dec 2026: after uninstalling and reinstalling, an alert the person
// had already seen came again. A reinstall is a new phone entry, so registration and
// the worker must not queue alerts that were already sent, or that are old.
func TestReinstallDoesNotResendSeenAlerts(t *testing.T) {
	db := settlementTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(ctx, `CREATE TABLE notifications(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),user_id uuid,order_id uuid,type text,title text,body text,data jsonb,is_read boolean DEFAULT false,created_at timestamptz DEFAULT now());
 CREATE TABLE user_push_tokens(id uuid PRIMARY KEY DEFAULT gen_random_uuid(),user_id uuid,expo_push_token text UNIQUE,platform text,sound_enabled boolean DEFAULT true,disabled_at timestamptz,last_seen_at timestamptz DEFAULT now(),created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now());
 CREATE TABLE notification_push_deliveries(notification_id uuid,push_token_id uuid,status text DEFAULT 'pending',attempts int DEFAULT 0,next_attempt_at timestamptz DEFAULT now(),expo_ticket_id text,last_error text DEFAULT '',sent_at timestamptz,receipt_checked_at timestamptz,updated_at timestamptz DEFAULT now(),PRIMARY KEY(notification_id,push_token_id));`)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"069_device_notification_channels.sql", "070_push_project_isolation.sql", "153_push_device_id.sql"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	user := "6f1d2c3b-0000-4000-8000-000000000001"
	app := fiber.New()
	nc := NewNotificationsController(db)
	app.Post("/register", func(c *fiber.Ctx) error { c.Locals("user_id", user); return nc.RegisterPushToken(c) })
	register := func(token string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/register", strings.NewReader(`{"token":"ExpoPushToken[`+token+`]","platform":"android"}`))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatal("register", token, err)
		}
	}
	register("first-install")
	// seen: sent to the first install a minute ago and never marked read in the app.
	// old: unread, from two hours ago (never sent). fresh: created just now, not yet sent.
	if _, err = db.Exec(ctx, `
		INSERT INTO notifications(id,user_id,title,created_at) VALUES
		 ('00000000-0000-4000-8000-00000000000a',$1,'seen',now()-interval '1 minute'),
		 ('00000000-0000-4000-8000-00000000000b',$1,'old',now()-interval '2 hours'),
		 ('00000000-0000-4000-8000-00000000000c',$1,'fresh',now())`, user); err != nil {
		t.Fatal(err)
	}
	// Registration already queued "seen" for the first install; mark it delivered.
	if _, err = db.Exec(ctx, `UPDATE notification_push_deliveries SET status='delivered',sent_at=now()`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `INSERT INTO notification_push_deliveries(notification_id,push_token_id,status,sent_at)
		 SELECT '00000000-0000-4000-8000-00000000000a',id,'delivered',now() FROM user_push_tokens ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	register("after-reinstall")
	queued := func() []string {
		t.Helper()
		rows, err := db.Query(ctx, `SELECT n.title FROM notification_push_deliveries d JOIN notifications n ON n.id=d.notification_id
			JOIN user_push_tokens p ON p.id=d.push_token_id WHERE p.expo_push_token='ExpoPushToken[after-reinstall]' ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var title string
			if err := rows.Scan(&title); err != nil {
				t.Fatal(err)
			}
			got = append(got, title)
		}
		return got
	}
	if got := queued(); len(got) != 1 || got[0] != "fresh" {
		t.Fatalf("reinstalled phone queued %v, want only [fresh]", got)
	}
}
