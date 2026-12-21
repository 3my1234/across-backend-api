package controllers

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Comments on adverts: comments and replies, counts that match what people see,
// removal by the writer or the advert's business, reports, blocks, and pages that
// stay fast on a very busy advert.
func TestAdvertCommentsThreadsCountsAndSafety(t *testing.T) {
	db, _, app := discoveryFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"140_advert_reactions.sql", "145_advert_count_lookup.sql", "148_advert_comments.sql", "148_advert_comments.sql", "151_events.sql", "154_event_link.sql"} {
		sql, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql)) // 148 twice: running it again changes nothing
	}
	exec(`CREATE TABLE IF NOT EXISTS social_blocks(blocker_id uuid,blocked_id uuid,created_at timestamptz DEFAULT now(),PRIMARY KEY(blocker_id,blocked_id))`)
	comments := NewAdvertCommentController(db, "isolated-discovery-test-key-never-production")
	app.Get("/adverts/comments/:comment_id/replies", comments.Replies)
	app.Get("/adverts/:kind/:id/comments", comments.List)
	app.Post("/adverts/comments/:comment_id/report", comments.Report)
	app.Delete("/adverts/comments/:comment_id", comments.Remove)
	app.Post("/adverts/:kind/:id/comments", comments.Create)
	app.Get("/counts", NewAdvertReactionController(db).Counts)

	provider, owner, product := uuid.NewString(), uuid.NewString(), uuid.NewString()
	amy, ben, cal, dee, eve := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO users(id,full_name) VALUES($1,'Shop Owner'),($2,'Amy'),($3,'Ben'),($4,'Cal'),($5,'Dee'),($6,'Eve')`, owner, amy, ben, cal, dee, eve)
	exec(`INSERT INTO provider_organizations(id,owner_user_id,business_name,verification_status) VALUES($1,$2,'Shop','approved')`, provider, owner)
	exec(`INSERT INTO provider_members(provider_id,user_id,role) VALUES($1,$2,'owner')`, provider, owner)
	exec(`INSERT INTO products(id,provider_id,title,is_active,moderation_status,published_at) VALUES($1,$2,'Shoes',true,'approved',now())`, product, provider)
	base := "/adverts/product/" + product + "/comments"
	post := func(actor, body, replyTo string, want int) map[string]any {
		t.Helper()
		payload := fmt.Sprintf(`{"body":%q,"reply_to":%q}`, body, replyTo)
		return communityCall(t, app, "POST", base, actor, payload, want)
	}
	total := func() float64 {
		t.Helper()
		return communityCall(t, app, "GET", base, "", "", 200)["total"].(float64)
	}
	list := func(actor string) []any {
		t.Helper()
		return communityCall(t, app, "GET", base, actor, "", 200)["items"].([]any)
	}

	// Empty or long comments are refused, and so are comments on adverts that are gone.
	post(amy, "   ", "", 400)
	post(amy, strings.Repeat("a", 501), "", 400)
	communityCall(t, app, "POST", "/adverts/product/"+uuid.NewString()+"/comments", amy, `{"body":"hi"}`, 404)

	first := post(amy, "How much for size 42?", "", 201)["comment"].(map[string]any)
	if first["name"] != "Amy" || first["mine"] != true || first["is_creator"] != false {
		t.Fatal("new comment", first)
	}
	post(ben, "Nice shoes", "", 201)
	reply := post(owner, "N15,000 delivered", first["id"].(string), 201)["comment"].(map[string]any)
	if reply["is_creator"] != true || reply["reply_to_name"] != "Amy" {
		t.Fatal("business reply is marked and names whom it answers", reply)
	}
	// A reply to a reply stays under the same top comment.
	deep := post(amy, "Thanks!", reply["id"].(string), 201)["comment"].(map[string]any)
	if deep["reply_to_name"] != "Shop Owner" {
		t.Fatal("reply to a reply", deep)
	}
	if got := total(); got != 4 {
		t.Fatal("total counts comments and replies", got)
	}
	top := list("")
	if len(top) != 2 || top[0].(map[string]any)["name"] != "Ben" || top[1].(map[string]any)["replies"].(float64) != 2 {
		t.Fatal("top comments newest first with reply counts", top)
	}
	replies := communityCall(t, app, "GET", "/adverts/comments/"+first["id"].(string)+"/replies", "", "", 200)["items"].([]any)
	if len(replies) != 2 || replies[0].(map[string]any)["id"] != reply["id"] {
		t.Fatal("replies oldest first", replies)
	}
	// The live counts the app polls include comments.
	counts := communityCall(t, app, "GET", "/counts?items=product:"+product, "", "", 200)["counts"].(map[string]any)["product:"+product].(map[string]any)
	if counts["comments"].(float64) != 4 {
		t.Fatal("counts endpoint", counts)
	}

	// Only the writer or the advert's business can remove; replies go with a comment.
	communityCall(t, app, "DELETE", "/adverts/comments/"+first["id"].(string), ben, "", 404)
	communityCall(t, app, "DELETE", "/adverts/comments/"+first["id"].(string), owner, "", 200)
	if got := total(); got != 1 {
		t.Fatal("business removed a comment and its replies", got)
	}
	communityCall(t, app, "DELETE", "/adverts/comments/"+first["id"].(string), owner, "", 404)
	post(cal, "reply to removed", first["id"].(string), 404)

	// Blocks hide comments both ways and stop replies.
	calComment := post(cal, "Blocked person speaking", "", 201)["comment"].(map[string]any)
	exec(`INSERT INTO social_blocks(blocker_id,blocked_id) VALUES($1,$2)`, dee, cal)
	for _, item := range list(dee) {
		if item.(map[string]any)["id"] == calComment["id"] {
			t.Fatal("blocked person's comment is hidden")
		}
	}
	post(dee, "reply", calComment["id"].(string), 403)
	if len(list("")) != 2 {
		t.Fatal("guests still see everything")
	}

	// Reports: never your own; three different people hide a comment and its replies.
	exec(`INSERT INTO users(id,full_name) VALUES($1,'Fay')`, uuid.NewString())
	communityCall(t, app, "POST", "/adverts/comments/"+calComment["id"].(string)+"/report", cal, `{"reason":"x"}`, 400)
	post(amy, "replying before it is hidden", calComment["id"].(string), 201)
	before := total()
	for _, who := range []string{amy, ben, amy, eve} {
		communityCall(t, app, "POST", "/adverts/comments/"+calComment["id"].(string)+"/report", who, `{"reason":"rude"}`, 200)
	}
	if got := total(); got != before-2 {
		t.Fatal("three reporters hide the comment and its reply", before, got)
	}
	var open int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM advert_comment_reports WHERE comment_id=$1`, calComment["id"]).Scan(&open); err != nil || open != 3 {
		t.Fatal("reports kept for review, once per person", open, err)
	}

	// Pages: 45 more comments come back 20 at a time with no repeats.
	for i := 0; i < 45; i++ {
		post(eve, fmt.Sprintf("comment %d", i), "", 201)
	}
	seen, cursor, pages := map[string]bool{}, "", 0
	for {
		path := base
		if cursor != "" {
			path += "?cursor=" + cursor
		}
		page := communityCall(t, app, "GET", path, "", "", 200)
		for _, item := range page["items"].([]any) {
			id := item.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatal("repeated comment across pages")
			}
			seen[id] = true
		}
		pages++
		cursor, _ = page["next_cursor"].(string)
		if cursor == "" {
			break
		}
	}
	if len(seen) != 46 || pages != 3 {
		t.Fatal("all comments in 3 pages", len(seen), pages)
	}
	communityCall(t, app, "GET", base+"?cursor=bad", "", "", 400)

	// A very busy advert: 100,000 comments. A page and the total stay quick because
	// both come from an index and a stored total, not from counting rows.
	// Bulk-loaded with the counting trigger paused (as migration 145 describes for bulk
	// imports), then the stored total is moved by the same amount.
	exec(`ALTER TABLE advert_comments DISABLE TRIGGER advert_comment_counts_trigger`)
	exec(`INSERT INTO advert_comments(kind,listing_id,user_id,body,created_at) SELECT 'product',$1::uuid,$2::uuid,'busy '||g,now()-interval '1 day'-g*interval '1 second' FROM generate_series(1,100000) g`, product, eve)
	exec(`ALTER TABLE advert_comments ENABLE TRIGGER advert_comment_counts_trigger`)
	exec(`UPDATE advert_reaction_counts SET comments=comments+100000 WHERE kind='product' AND listing_id=$1`, product)
	exec(`ANALYZE advert_comments`)
	start := time.Now()
	for i := 0; i < 20; i++ {
		list(amy)
	}
	each := time.Since(start) / 20
	t.Logf("first page with 100,000 comments: %v each", each.Round(time.Microsecond))
	if each > 150*time.Millisecond {
		t.Fatal("first page too slow on a busy advert", each)
	}
	if got := total(); got < 100000 {
		t.Fatal("running total includes the bulk comments", got)
	}
}
