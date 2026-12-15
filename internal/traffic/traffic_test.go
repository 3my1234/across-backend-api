package traffic

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestSlowdownRisesAtOnceAndRelaxesSlowly(t *testing.T) {
	for _, tc := range []struct {
		percent   float64
		now, want int
		since     time.Duration
	}{{59, 1, 1, time.Hour}, {60, 1, 2, 0}, {80, 1, 4, 0}, {80, 2, 4, 0}, {45, 4, 4, time.Minute}, {45, 4, 2, time.Hour}, {55, 4, 4, time.Hour}, {40, 2, 2, time.Hour}, {30, 2, 1, time.Hour}} {
		if got := nextSlowdown(tc.percent, tc.now, tc.since); got != tc.want {
			t.Errorf("%+v got %d", tc, got)
		}
	}
	if nextQueue(99, true, false) || !nextQueue(100, true, false) || !nextQueue(90, true, true) || nextQueue(84, true, true) || nextQueue(150, false, true) {
		t.Error("waiting line thresholds")
	}
	if videoMode(39999, 50000) != "auto" || videoMode(40000, 50000) != "tap" || videoMode(50000, 50000) != "off" || videoMode(0, 0) != "off" {
		t.Error("video levels")
	}
}

func TestOldReadingNeverClosesATL(t *testing.T) {
	current.Store(&Snapshot{QueueActive: true, Slowdown: 4, VideoMode: "auto", measuredAt: time.Now().Add(-5 * time.Minute)})
	defer current.Store(nil)
	if s := Now(); s.QueueActive || s.Slowdown != 1 {
		t.Fatal("stale reading still protects", s)
	}
	current.Store(nil)
	if s := Now(); s.QueueActive || s.Slowdown != 1 || s.VideoMode != "auto" || s.Launch.Active {
		t.Fatal("unknown must mean normal", s)
	}
}

func TestMeasureAddsUpServersAndWarnsOwner(t *testing.T) {
	if os.Getenv("SETTLEMENT_TEST_LOCAL") != "true" {
		t.Skip("local PostgreSQL only")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil || (cfg.ConnConfig.Host != "127.0.0.1" && cfg.ConnConfig.Host != "localhost") {
		t.Fatal("loopback database required")
	}
	schema := "traffic_test_" + uuid.NewString()[:8]
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	must := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	must("CREATE SCHEMA " + schema)
	defer db.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	// Only the two settings tables from the real migration are needed here.
	raw, err := os.ReadFile("../../migrations/149_free_launch.sql")
	if err != nil {
		t.Fatal(err)
	}
	must(`CREATE TABLE discovery_video_watch(day date,watched_ms bigint);
 CREATE TABLE email_suppressions(email text PRIMARY KEY);
 CREATE TABLE email_outbox(dedupe_key text UNIQUE,recipient_email text,recipient_name text,template_type text,payload jsonb,status text)`)
	must(string(raw[:strings.Index(string(raw), "-- Customer-facing identity")]))
	server := miniredis.RunT(t)
	cache := redis.NewClient(&redis.Options{Addr: server.Addr()})
	now := time.Now().Truncate(time.Minute).Add(30 * time.Second)
	defer current.Store(nil)
	// Two servers, the same person on both, and one other person.
	for i := 0; i < 2; i++ {
		requests.Store(6120)
		Seen("same")
		Seen(fmt.Sprintf("person-%d", i%1))
		if err = flush(ctx, cache, now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err = Measure(ctx, db, cache, now); err != nil {
		t.Fatal(err)
	}
	if err = Load(ctx, db); err != nil {
		t.Fatal(err)
	}
	var online int
	var rps float64
	_ = db.QueryRow(ctx, `SELECT online_people,requests_per_second::float8 FROM service_load`).Scan(&online, &rps)
	if online != 2 || rps != 102 {
		t.Fatal("reading", online, rps)
	}
	if s := Now(); s.Slowdown != 4 || s.QueueActive {
		t.Fatal("85% full: slow phones, keep the door open", s)
	}
	mails := func() (n int) {
		_ = db.QueryRow(ctx, `SELECT count(*) FROM email_outbox`).Scan(&n)
		return
	}
	if mails() != 1 {
		t.Fatal("owner warning", mails())
	}
	// A second server within the same half minute does nothing; later the same day there is no second email.
	if err = Measure(ctx, db, cache, now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	must(`INSERT INTO discovery_video_watch VALUES(date_trunc('month',now())::date,$1)`, int64(50001)*60000)
	must(`UPDATE service_load SET video_checked_at=NULL,capacity_rps=100`)
	if err = Measure(ctx, db, cache, now.Add(29*time.Second)); err != nil {
		t.Fatal(err)
	}
	_ = Load(ctx, db)
	if s := Now(); !s.QueueActive || s.VideoMode != "off" {
		t.Fatal("full", s)
	}
	if mails() != 3 {
		t.Fatal("one email for 100% full and one for videos", mails())
	}
	must(`UPDATE service_load SET slowdown=1,queue_enabled=false`)
	_ = Load(ctx, db)
	if s := Now(); s.QueueActive || s.Slowdown != 1 {
		t.Fatal("the owner's setting wins", s)
	}
}

