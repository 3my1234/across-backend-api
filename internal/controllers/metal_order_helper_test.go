package controllers

import (
	"context"
	"crypto/md5"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// swapMetalNames exchanges gold and diamond (any case) the way migration 135
// does, leaving plan codes such as provider-diamond alone.
func swapMetalNames(s string) string {
	words := map[string]string{"gold": "diamond", "diamond": "gold", "Gold": "Diamond", "Diamond": "Gold", "GOLD": "DIAMOND", "DIAMOND": "GOLD"}
	var b strings.Builder
	for i := 0; i < len(s); {
		swapped := false
		for from, to := range words {
			if !strings.HasPrefix(s[i:], from) {
				continue
			}
			prev, next := byte(' '), byte(' ')
			if i > 0 {
				prev = s[i-1]
			}
			if i+len(from) < len(s) {
				next = s[i+len(from)]
			}
			letter := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
			if letter(prev) || prev == '-' || (next >= 'a' && next <= 'z') {
				continue
			}
			b.WriteString(to)
			i += len(from)
			swapped = true
			break
		}
		if !swapped {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

func TestSwapMetalNames(t *testing.T) {
	in := `WHEN 'gold' THEN 3 WHEN 'diamond' THEN 4 policy.diamond_enabled "Gold or Diamond" 'provider-diamond' golden`
	want := `WHEN 'diamond' THEN 3 WHEN 'gold' THEN 4 policy.gold_enabled "Diamond or Gold" 'provider-diamond' golden`
	if got := swapMetalNames(in); got != want {
		t.Fatalf("got %s", got)
	}
}

// applyMetalOrderSwap brings a test database built from older migrations to the
// state migration 135 leaves production in. It is safe to call more than once:
// a function or column already brought over is skipped.
func applyMetalOrderSwap(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	safetyExec(t, db, `CREATE TABLE IF NOT EXISTS metal_order_done(name text PRIMARY KEY, mark text NOT NULL)`)
	var hasPlans bool
	if err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='provider_subscription_plans' AND column_name='badge_tier')`).Scan(&hasPlans); err != nil {
		t.Fatal(err)
	}
	var plansDone bool
	_ = db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_order_done WHERE name='plans')`).Scan(&plansDone)
	if hasPlans && !plansDone {
		safetyExec(t, db, `UPDATE provider_subscription_plans SET name=CASE code WHEN 'provider-business' THEN 'Gold' ELSE 'Diamond' END,
 badge_tier=CASE code WHEN 'provider-business' THEN 'gold' ELSE 'diamond' END WHERE code IN ('provider-business','provider-diamond');
 INSERT INTO metal_order_done VALUES ('plans','done')`)
	}
	var hasPolicy bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('provider_video_launch_policy') IS NOT NULL`).Scan(&hasPolicy); err != nil {
		t.Fatal(err)
	}
	if hasPolicy {
		has := func(col string) bool {
			var ok bool
			if err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='provider_video_launch_policy' AND column_name=$1)`, col).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			return ok
		}
		done := func(col string) bool {
			var ok bool
			_ = db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM metal_order_done WHERE name=$1)`, "col:"+col).Scan(&ok)
			return ok
		}
		for _, c := range []string{"videos_per_listing", "provider_videos", "max_seconds", "watch_minutes"} {
			if has("diamond_"+c) && has("gold_"+c) && !done(c) {
				safetyExec(t, db, fmt.Sprintf(`ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_%[1]s TO swap_%[1]s;
 ALTER TABLE provider_video_launch_policy RENAME COLUMN gold_%[1]s TO diamond_%[1]s;
 ALTER TABLE provider_video_launch_policy RENAME COLUMN swap_%[1]s TO gold_%[1]s;
 INSERT INTO metal_order_done VALUES ('col:%[1]s','done')`, c))
			}
		}
		if has("diamond_enabled") {
			safetyExec(t, db, `ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_enabled TO gold_enabled`)
		}
	}
	rows, err := db.Query(ctx, `SELECT p.proname, pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
 WHERE n.nspname=current_schema() AND p.prokind='f' AND p.proname IN ('enforce_provider_video_launch_policy','provider_active_job_limit','enforce_provider_listing_capacity','provider_tier_benefits','reconcile_referral_reward')`)
	if err != nil {
		t.Fatal(err)
	}
	type fn struct{ name, def string }
	var fns []fn
	for rows.Next() {
		var f fn
		if err := rows.Scan(&f.name, &f.def); err != nil {
			t.Fatal(err)
		}
		fns = append(fns, f)
	}
	rows.Close()
	for _, f := range fns {
		var mark string
		_ = db.QueryRow(ctx, `SELECT mark FROM metal_order_done WHERE name=$1`, "fn:"+f.name).Scan(&mark)
		if mark == fmt.Sprintf("%x", md5.Sum([]byte(f.def))) {
			continue
		}
		swapped := swapMetalNames(f.def)
		safetyExec(t, db, swapped)
		var now string
		if err := db.QueryRow(ctx, `SELECT pg_get_functiondef(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname=current_schema() AND p.proname=$1`, f.name).Scan(&now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO metal_order_done VALUES ($1,$2) ON CONFLICT(name) DO UPDATE SET mark=EXCLUDED.mark`, "fn:"+f.name, fmt.Sprintf("%x", md5.Sum([]byte(now)))); err != nil {
			t.Fatal(err)
		}
	}
}
