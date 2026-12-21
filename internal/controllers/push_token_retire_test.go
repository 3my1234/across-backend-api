package controllers

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// One phone must get each alert once: a token from an earlier Expo project on the
// same account is retired when the current app registers, reinstalls cannot pile up
// beyond a few active phones per platform, and nobody else's phones are touched.
func TestRegisterRetiresStalePushTokens(t *testing.T) {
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
	oldProject, newProject := uuid.NewString(), uuid.NewString()
	user, other := uuid.NewString(), uuid.NewString()
	app := fiber.New()
	nc := NewNotificationsController(db)
	app.Post("/register/:user", func(c *fiber.Ctx) error { c.Locals("user_id", c.Params("user")); return nc.RegisterPushToken(c) })
	register := func(who, token, platform, project string) {
		t.Helper()
		body := `{"token":"ExpoPushToken[` + token + `]","platform":"` + platform + `"`
		if project != "" {
			body += `,"expo_project_id":"` + project + `"`
		}
		req := httptest.NewRequest("POST", "/register/"+who, strings.NewReader(body+`}`))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			b, _ := io.ReadAll(res.Body)
			t.Fatalf("register %s: %d %s", token, res.StatusCode, b)
		}
	}
	active := func(who string) map[string]bool {
		t.Helper()
		rows, err := db.Query(ctx, `SELECT expo_push_token FROM user_push_tokens WHERE user_id=$1::uuid AND disabled_at IS NULL`, who)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string]bool{}
		for rows.Next() {
			var token string
			if err := rows.Scan(&token); err != nil {
				t.Fatal(err)
			}
			got[strings.TrimSuffix(strings.TrimPrefix(token, "ExpoPushToken["), "]")] = true
		}
		return got
	}
	want := func(who string, tokens ...string) {
		t.Helper()
		got := active(who)
		if len(got) != len(tokens) {
			t.Fatalf("active=%v want %v", got, tokens)
		}
		for _, token := range tokens {
			if !got[token] {
				t.Fatalf("active=%v want %v", got, tokens)
			}
		}
	}

	// An entry from a build too old to name its project stops once a newer build registers.
	register(user, "legacy", "android", "")
	want(user, "legacy")
	register(user, "old", "android", oldProject)
	register(user, "ios", "ios", oldProject)
	register(other, "theirs", "android", oldProject)
	want(user, "old", "ios")

	// An alert still waiting for the old entry must not stay queued once that entry retires.
	if _, err = db.Exec(ctx, `INSERT INTO notification_push_deliveries(notification_id,push_token_id) SELECT gen_random_uuid(),id FROM user_push_tokens WHERE expo_push_token IN('ExpoPushToken[old]','ExpoPushToken[theirs]')`); err != nil {
		t.Fatal(err)
	}

	// The same phone on the current build: the old-project entry stops; iPhone and others stay.
	register(user, "new1", "android", newProject)
	want(user, "new1", "ios")
	want(other, "theirs")
	var closed, waiting int
	if err = db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='failed'),count(*) FILTER (WHERE status='pending') FROM notification_push_deliveries`).Scan(&closed, &waiting); err != nil || closed != 1 || waiting != 1 {
		t.Fatalf("closed=%d waiting=%d %v (old entry's alert closes, other user's stays)", closed, waiting, err)
	}

	// Reinstalls on the current project keep only the three most recently seen.
	for _, token := range []string{"new2", "new3", "new4"} {
		if _, err = db.Exec(ctx, `UPDATE user_push_tokens SET last_seen_at=last_seen_at-interval '1 minute'`); err != nil {
			t.Fatal(err)
		}
		register(user, token, "android", newProject)
	}
	want(user, "new2", "new3", "new4", "ios")

	// A retired phone that opens the app again comes back, and the oldest one steps aside.
	if _, err = db.Exec(ctx, `UPDATE user_push_tokens SET last_seen_at=last_seen_at-interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	register(user, "new1", "android", newProject)
	want(user, "new1", "new3", "new4", "ios")
	// One phone = one entry: the same phone registering a new token (even for another
	// account) retires its older entry; a phone without an ID is left alone.
	phone := func(who, token, device string) {
		t.Helper()
		body := `{"token":"ExpoPushToken[` + token + `]","platform":"android","expo_project_id":"` + newProject + `","device_id":"` + device + `"}`
		req := httptest.NewRequest("POST", "/register/"+who, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatal("register with phone id", err, res.StatusCode)
		}
	}
	phone(user, "phone-a-1", "android-id-aaaa")
	phone(other, "phone-a-2", "android-id-aaaa")
	if active(user)["phone-a-1"] || !active(other)["phone-a-2"] {
		t.Fatal("the phone's older entry must be retired", active(user), active(other))
	}
	phone(user, "phone-b-1", "android-id-bbbb")
	if !active(user)["phone-b-1"] || !active(other)["phone-a-2"] {
		t.Fatal("another phone is not touched", active(user), active(other))
	}

}
