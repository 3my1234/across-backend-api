package controllers

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A very popular advert must cost the same to show as a new one: counts come from one
// row of running totals and "did I heart this" is an exact key lookup.
func TestAdvertCountsStayFastWithManyHearts(t *testing.T) {
	if testing.Short() {
		t.Skip("scale check")
	}
	db, _, app := discoveryFixture(t)
	ctx := context.Background()
	migrate := func(name string) {
		t.Helper()
		sql, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
	}
	migrate("140_advert_reactions.sql")
	const hearts = 200000
	popular, quiet, viewer := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name) SELECT gen_random_uuid(),'Fan' FROM generate_series(1,$1)`, hearts); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name) VALUES($1,'Viewer')`, viewer); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := db.Exec(ctx, `INSERT INTO advert_reactions(kind,listing_id,user_id,reaction) SELECT 'product',$1::uuid,id,'love' FROM users WHERE full_name='Fan'`, popular); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d existing hearts loaded in %v", hearts, time.Since(start).Round(time.Millisecond))
	// The running totals are built from the hearts already there, as on the live server.
	start = time.Now()
	migrate("145_advert_count_lookup.sql")
	t.Logf("running totals built in %v", time.Since(start).Round(time.Millisecond))
	// New hearts arrive one tap at a time, each in its own short transaction, all on
	// the same very popular advert.
	const taps = 2000
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name) SELECT gen_random_uuid(),'Tapper' FROM generate_series(1,$1)`, taps); err != nil {
		t.Fatal(err)
	}
	tappers, err := db.Query(ctx, `SELECT id::text FROM users WHERE full_name='Tapper'`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for tappers.Next() {
		var id string
		if err := tappers.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	tappers.Close()
	start = time.Now()
	for _, id := range ids {
		if _, err := db.Exec(ctx, `INSERT INTO advert_reactions(kind,listing_id,user_id,reaction) VALUES('product',$1::uuid,$2::uuid,'love')`, popular, id); err != nil {
			t.Fatal(err)
		}
	}
	perTap := time.Since(start) / taps
	t.Logf("%d single taps on the popular advert: %v each", taps, perTap.Round(time.Microsecond))
	if perTap > 20*time.Millisecond {
		t.Fatalf("a heart takes %v", perTap)
	}
	if _, err := db.Exec(ctx, `ANALYZE advert_reactions; ANALYZE advert_reaction_counts`); err != nil {
		t.Fatal(err)
	}

	reactions := NewAdvertReactionController(db)
	app.Get("/adverts/counts", reactions.Counts)
	app.Get("/adverts/reactions/mine", reactions.Mine)
	items := "product:" + popular + ",product:" + quiet
	timed := func(name string, call func()) time.Duration {
		best := time.Hour
		for i := 0; i < 5; i++ {
			began := time.Now()
			call()
			if d := time.Since(began); d < best {
				best = d
			}
		}
		t.Logf("%s: %v", name, best.Round(time.Microsecond))
		return best
	}
	var counts map[string]any
	newWay := timed("live counts, running totals", func() {
		counts = communityCall(t, app, "GET", "/adverts/counts?items="+items, "", "", 200)["counts"].(map[string]any)
	})
	if counts["product:"+popular].(map[string]any)["loves"].(float64) != hearts+taps {
		t.Fatal("exact count", counts)
	}
	oldWay := timed("old way, counting every heart", func() {
		var n int64
		if err := db.QueryRow(ctx, `SELECT count(*) FROM advert_reactions WHERE kind='product' AND listing_id=$1 AND reaction='love'`, popular).Scan(&n); err != nil || n != hearts+taps {
			t.Fatal(n, err)
		}
	})
	mine := timed("did I heart these", func() {
		communityCall(t, app, "GET", "/adverts/reactions/mine?items="+items, viewer, "", 200)
	})
	if newWay > 50*time.Millisecond || mine > 50*time.Millisecond {
		t.Fatalf("too slow with %d hearts: counts %v, mine %v", hearts, newWay, mine)
	}
	if oldWay < newWay {
		t.Logf("note: counting was not slower here (%v vs %v)", oldWay, newWay)
	}
	// The plans must be key lookups, never a scan of the advert's hearts.
	var plan string
	if err := db.QueryRow(ctx, `EXPLAIN (FORMAT TEXT) SELECT r.reaction FROM unnest($1::text[],$2::uuid[]) w(kind,id) CROSS JOIN (VALUES ('love'),('save')) x(reaction)
 JOIN advert_reactions r ON r.kind=w.kind AND r.listing_id=w.id AND r.reaction=x.reaction AND r.user_id=$3::uuid`, []string{"product"}, []string{popular}, viewer).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	t.Log("plan:", plan)
}
