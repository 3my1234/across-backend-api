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

// Events v1: only approved businesses post, with their own poster and a video of up to
// two minutes; browsing, filters, "I'm going" with one reminder, hearts, comments with
// heart/thumbs-down, reports and cancelling.
func TestEventsPostBrowseGoingCommentsAndSafety(t *testing.T) {
	db, _, app := discoveryFixture(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS provider_image_assets(url text,provider_id uuid,size_bytes bigint DEFAULT 0)`)
	exec(`CREATE TABLE IF NOT EXISTS provider_post_video_assets(url text,provider_id uuid,duration_seconds float8,size_bytes bigint,thumbnail_url text)`)
	exec(`CREATE TABLE IF NOT EXISTS social_blocks(blocker_id uuid,blocked_id uuid,created_at timestamptz DEFAULT now(),PRIMARY KEY(blocker_id,blocked_id))`)
	exec(`CREATE OR REPLACE FUNCTION provider_current_benefits(p uuid) RETURNS jsonb LANGUAGE sql AS $$ SELECT '{"max_video_bytes":1073741824}'::jsonb $$`)
	for _, name := range []string{"140_advert_reactions.sql", "145_advert_count_lookup.sql", "148_advert_comments.sql", "151_events.sql", "151_events.sql", "154_event_link.sql"} {
		sql, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql)) // 151 twice: running it again changes nothing
	}
	events := NewEventController(db, "isolated-discovery-test-key-never-production")
	comments := events.comments
	reactions := NewAdvertReactionController(db)
	app.Get("/ev", events.List)
	app.Get("/ev/:id", events.Get)
	app.Post("/ev", events.Create)
	app.Put("/ev/:id", events.Update)
	app.Delete("/ev/:id", events.Remove)
	app.Post("/ev/:id/going", events.Going)
	app.Delete("/ev/:id/going", events.Going)
	app.Post("/ev/:id/report", events.Report)
	app.Get("/my-going", events.MyGoing)
	app.Get("/mine", events.Mine)
	app.Post("/adverts/comments/:comment_id/vote", comments.Vote)
	app.Get("/adverts/:kind/:id/comments", comments.List)
	app.Post("/adverts/:kind/:id/comments", comments.Create)
	app.Post("/adverts/:kind/:id/:reaction", reactions.Add)
	app.Get("/saved", reactions.Saved)

	provider, pending, owner, newbie := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	people := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	exec(`INSERT INTO users(id,full_name) VALUES($1,'Party Owner'),($2,'New Biz')`, owner, newbie)
	for i, p := range people {
		exec(`INSERT INTO users(id,full_name) VALUES($1,$2)`, p, fmt.Sprintf("Student %d", i))
	}
	exec(`INSERT INTO provider_organizations(id,owner_user_id,business_name,verification_status) VALUES($1,$2,'LASU Vibes','approved'),($3,$4,'Waiting Biz','pending')`, provider, owner, pending, newbie)
	exec(`INSERT INTO provider_members(provider_id,user_id,role) VALUES($1,$2,'owner'),($3,$4,'owner')`, provider, owner, pending, newbie)
	poster, video, long := "https://cdn.test/poster.jpg", "https://cdn.test/v/ok.m3u8", "https://cdn.test/v/long.m3u8"
	exec(`INSERT INTO provider_image_assets(url,provider_id) VALUES($1,$2),($1,$3)`, poster, provider, pending)
	exec(`INSERT INTO provider_post_video_assets(url,provider_id,duration_seconds,size_bytes) VALUES($1,$3,118,1000),($2,$3,130,1000)`, video, long, provider)

	lagosNow := time.Now().In(lagos)
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	body := func(title, starts, videoURL, posterURL, campus string) string {
		return fmt.Sprintf(`{"title":%q,"starts_at":%q,"venue":"Main Auditorium","city":"Ojo","region":"Lagos","campus":%q,"latitude":6.47,"longitude":3.2,"poster_url":%q,"video_url":%q,"category":"party"}`, title, starts, campus, posterURL, videoURL)
	}
	// Only approved businesses, with their own poster and a video of two minutes or less.
	communityCall(t, app, "POST", "/ev", newbie, body("Freshers Night", at(48*time.Hour), "", poster, ""), 422) // not approved yet
	communityCall(t, app, "POST", "/ev", people[0], body("Freshers Night", at(48*time.Hour), "", poster, ""), 403)
	communityCall(t, app, "POST", "/ev", owner, body("Freshers Night", at(48*time.Hour), "", "https://elsewhere.test/x.jpg", ""), 422)
	communityCall(t, app, "POST", "/ev", owner, body("Freshers Night", at(48*time.Hour), long, poster, ""), 422) // 130 s video
	communityCall(t, app, "POST", "/ev", owner, body("Ended", at(-30*time.Hour), "", poster, ""), 422)
	communityCall(t, app, "POST", "/ev", owner, `{"title":"x","starts_at":"soon"}`, 422)
	party := communityCall(t, app, "POST", "/ev", owner, body("Freshers Night", at(48*time.Hour), video, poster, "LASU"), 201)
	partyID := party["id"].(string)
	if party["video_url"] != video || party["free"] != true || party["can_edit"] != true || party["ends_at"] == "" {
		t.Fatalf("created event: %v", party)
	}
	soon := communityCall(t, app, "POST", "/ev", owner, body("Pool Party", at(2*time.Hour), "", poster, ""), 201)["id"].(string)
	far := communityCall(t, app, "POST", "/ev", owner, `{"title":"Abuja Concert","starts_at":"`+at(72*time.Hour)+`","venue":"Eagle Square","city":"Abuja","poster_url":"`+poster+`","price_ngn":5000,"ticket_note":"DM to buy"}`, 201)["id"].(string)

	// Browse: soonest first, filters by city, campus, today and distance.
	list := func(query, actor string) []any {
		t.Helper()
		return communityCall(t, app, "GET", "/ev"+query, actor, "", 200)["items"].([]any)
	}
	all := list("", "")
	if len(all) != 3 || all[0].(map[string]any)["id"] != soon {
		t.Fatalf("soonest first: %v", all)
	}
	if got := list("?campus=lasu", ""); len(got) != 1 || got[0].(map[string]any)["id"] != partyID {
		t.Fatalf("campus filter: %v", got)
	}
	if got := list("?city=abuja", ""); len(got) != 1 || got[0].(map[string]any)["price_ngn"].(float64) != 5000 || got[0].(map[string]any)["free"] != false {
		t.Fatalf("city filter and price: %v", got)
	}
	near := list("?lat=6.5&lng=3.3", "")
	if len(near) != 2 || near[0].(map[string]any)["distance_km"] == nil {
		t.Fatalf("near me (events without a location are left out): %v", near)
	}
	if got := list("?when=today", ""); lagosNow.Add(2*time.Hour).Day() == lagosNow.Day() && (len(got) != 1 || got[0].(map[string]any)["id"] != soon) {
		t.Fatalf("today: %v", got)
	}
	first := all[0].(map[string]any)
	cursor := strings.Replace(first["starts_at"].(string), "Z", "Z", 1)
	if parsed, err := time.Parse(time.RFC3339, cursor); err == nil {
		after := list("?cursor="+parsed.UTC().Format(time.RFC3339Nano)+"_"+soon, "")
		for _, item := range after {
			if item.(map[string]any)["id"] == soon {
				t.Fatal("cursor must move past the first event")
			}
		}
	}
	communityCall(t, app, "GET", "/ev?cursor=bad", "", "", 400)

	// "I'm going": once per person, counted, listed, and reminded once.
	communityCall(t, app, "POST", "/ev/"+partyID+"/going", people[0], "", 200)
	if r := communityCall(t, app, "POST", "/ev/"+partyID+"/going", people[0], "", 200); r["going"].(float64) != 1 || r["i_am_going"] != true {
		t.Fatalf("going twice counts once: %v", r)
	}
	communityCall(t, app, "POST", "/ev/"+partyID+"/going", people[1], "", 200)
	if r := communityCall(t, app, "DELETE", "/ev/"+partyID+"/going", people[1], "", 200); r["going"].(float64) != 1 {
		t.Fatalf("not going any more: %v", r)
	}
	if mine := communityCall(t, app, "GET", "/my-going", people[0], "", 200)["items"].([]any); len(mine) != 1 || mine[0].(map[string]any)["i_am_going"] != true {
		t.Fatalf("my events: %v", mine)
	}
	communityCall(t, app, "POST", "/ev/"+soon+"/going", people[2], "", 200) // joins 2 h before: no reminder needed
	exec(`UPDATE community_events SET starts_at=now()+interval '2 hours',ends_at=now()+interval '8 hours' WHERE id=$1`, partyID)
	sent, err := RunEventReminders(ctx, db)
	if err != nil || sent != 1 {
		t.Fatalf("one reminder for the person going: sent=%d err=%v", sent, err)
	}
	if again, _ := RunEventReminders(ctx, db); again != 0 {
		t.Fatalf("reminders are sent once: %d", again)
	}
	var reminderFor, reminderEvent string
	if err := db.QueryRow(ctx, `SELECT user_id::text,data->>'event_id' FROM notifications WHERE type='event_reminder'`).Scan(&reminderFor, &reminderEvent); err != nil || reminderFor != people[0] || reminderEvent != partyID {
		t.Fatalf("reminder target: %s %s %v", reminderFor, reminderEvent, err)
	}

	// Hearts and comments use the advert tables; saved adverts never list events.
	communityCall(t, app, "POST", "/adverts/event/"+partyID+"/love", people[0], "", 200)
	communityCall(t, app, "POST", "/adverts/event/"+partyID+"/save", people[0], "", 200)
	if saved := communityCall(t, app, "GET", "/saved", people[0], "", 200)["items"].([]any); len(saved) != 0 {
		t.Fatalf("older apps' saved list must not show events: %v", saved)
	}
	if got := communityCall(t, app, "GET", "/ev/"+partyID, people[0], "", 200); got["loves"].(float64) != 1 || got["loved"] != true || got["i_am_going"] != true {
		t.Fatalf("event detail: %v", got)
	}
	base := "/adverts/event/" + partyID + "/comments"
	rude := communityCall(t, app, "POST", base, people[0], `{"body":"this party is trash"}`, 201)["comment"].(map[string]any)["id"].(string)
	hostReply := communityCall(t, app, "POST", base, owner, `{"body":"see you there!"}`, 201)["comment"].(map[string]any)
	if hostReply["is_creator"] != true {
		t.Fatalf("the organiser is marked as the creator: %v", hostReply)
	}
	communityCall(t, app, "POST", "/adverts/comments/"+rude+"/vote", people[0], `{"vote":1}`, 400) // not your own
	communityCall(t, app, "POST", "/adverts/comments/"+rude+"/vote", people[1], `{"vote":2}`, 400)
	if r := communityCall(t, app, "POST", "/adverts/comments/"+rude+"/vote", people[1], `{"vote":1}`, 200); r["likes"].(float64) != 1 {
		t.Fatalf("heart: %v", r)
	}
	communityCall(t, app, "POST", "/adverts/comments/"+rude+"/vote", people[1], `{"vote":-1}`, 200) // changes mind: heart becomes thumbs-down
	for _, p := range people[2:] {
		communityCall(t, app, "POST", "/adverts/comments/"+rude+"/vote", p, `{"vote":-1}`, 200)
	}
	var likes, dislikes int
	_ = db.QueryRow(ctx, `SELECT likes,dislikes FROM advert_comments WHERE id=$1`, rude).Scan(&likes, &dislikes)
	if likes != 0 || dislikes != 5 {
		t.Fatalf("vote totals: likes=%d dislikes=%d", likes, dislikes)
	}
	for _, raw := range communityCall(t, app, "GET", base, people[1], "", 200)["items"].([]any) {
		item := raw.(map[string]any)
		if item["id"] == rude && (item["low_rated"] != true || item["my_vote"].(float64) != -1 || item["likes"].(float64) != 0) {
			t.Fatalf("a much-disliked comment folds away; the dislike count is never sent: %v", item)
		}
		if _, shown := item["dislikes"]; shown {
			t.Fatal("the thumbs-down count must never be sent")
		}
	}
	communityCall(t, app, "POST", "/adverts/comments/"+rude+"/vote", people[1], `{"vote":0}`, 200)
	_ = db.QueryRow(ctx, `SELECT dislikes FROM advert_comments WHERE id=$1`, rude).Scan(&dislikes)
	if dislikes != 4 {
		t.Fatalf("taking a vote back: %d", dislikes)
	}

	// Only the business edits; reports hide after five people; the owner cannot report.
	communityCall(t, app, "PUT", "/ev/"+far, people[0], `{"title":"Stolen","starts_at":"`+at(72*time.Hour)+`","venue":"Somewhere","city":"Abuja","poster_url":"`+poster+`"}`, 404)
	communityCall(t, app, "PUT", "/ev/"+far, owner, `{"title":"Abuja Concert Live","starts_at":"`+at(72*time.Hour)+`","venue":"Eagle Square","city":"Abuja","poster_url":"`+poster+`","link_url":"http://tickets.example.com"}`, 422)
	if r := communityCall(t, app, "PUT", "/ev/"+far, owner, `{"title":"Abuja Concert Live","starts_at":"`+at(72*time.Hour)+`","venue":"Eagle Square","city":"Abuja","poster_url":"`+poster+`","link_url":"Tickets.Example.com/abuja"}`, 200); r["link_url"] != "https://tickets.example.com/abuja" {
		t.Fatalf("organiser link not saved cleanly: %v", r["link_url"])
	}
	if r := communityCall(t, app, "PUT", "/ev/"+far, owner, `{"title":"Abuja Concert Live","starts_at":"`+at(72*time.Hour)+`","venue":"Eagle Square","city":"Abuja","poster_url":"`+poster+`"}`, 200); r["title"] != "Abuja Concert Live" || r["link_url"] != "" {
		t.Fatalf("edit: %v", r)
	}
	communityCall(t, app, "POST", "/ev/"+far+"/report", owner, `{}`, 400)
	for _, p := range people[:5] {
		communityCall(t, app, "POST", "/ev/"+far+"/report", p, `{"reason":"fake"}`, 200)
	}
	communityCall(t, app, "GET", "/ev/"+far, people[0], "", 404)
	if got := communityCall(t, app, "GET", "/ev/"+far, owner, "", 200); got["status"] != "hidden" {
		t.Fatalf("the business still sees its hidden event: %v", got)
	}
	communityCall(t, app, "POST", "/adverts/event/"+far+"/comments", people[0], `{"body":"hi"}`, 404)

	// Cancelling tells everyone going.
	communityCall(t, app, "DELETE", "/ev/"+partyID+"?cancel=1", people[0], "", 404)
	if r := communityCall(t, app, "DELETE", "/ev/"+partyID+"?cancel=1", owner, "", 200); r["status"] != "cancelled" {
		t.Fatalf("cancel: %v", r)
	}
	var told int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE type='event_cancelled' AND data->>'event_id'=$1`, partyID).Scan(&told)
	if told != 1 {
		t.Fatalf("people going are told: %d", told)
	}
	if got := list("", ""); len(got) != 1 || got[0].(map[string]any)["id"] != soon {
		t.Fatalf("cancelled and hidden events leave the list: %v", got)
	}
	if mine := communityCall(t, app, "GET", "/mine", owner, "", 200)["items"].([]any); len(mine) != 3 {
		t.Fatalf("the business sees its own events (cancelled and hidden too): %d", len(mine))
	}
	// Limits: five new events a day per business.
	for i := 0; i < 2; i++ {
		communityCall(t, app, "POST", "/ev", owner, body(fmt.Sprintf("Extra %d", i), at(96*time.Hour), "", poster, ""), 201)
	}
	communityCall(t, app, "POST", "/ev", owner, body("One too many", at(96*time.Hour), "", poster, ""), 422)
	var refusals int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM community_events WHERE title='One too many'`).Scan(&refusals)
	if refusals != 0 {
		t.Fatal("the sixth event of the day must not be saved")
	}
	// The team reviews reported events: the hidden one is listed with its reasons,
	// restoring shows it again and closes the reports; removing takes it down.
	exec(`CREATE TABLE IF NOT EXISTS admin_audit_logs(actor_id uuid,action text,entity_type text,entity_id uuid,priority text DEFAULT 'normal',metadata jsonb)`)
	app.Get("/admin/events/reports", events.AdminReports)
	app.Post("/admin/events/:id/:action", events.AdminDecide)
	queue := communityCall(t, app, "GET", "/admin/events/reports", owner, "", 200)["items"].([]any)
	if len(queue) != 1 || queue[0].(map[string]any)["id"] != far || queue[0].(map[string]any)["open_reports"] != float64(5) ||
		len(queue[0].(map[string]any)["reports"].([]any)) != 5 {
		t.Fatalf("the hidden event waits for the team with its reports: %v", queue)
	}
	communityCall(t, app, "POST", "/admin/events/"+far+"/keep", owner, "", 409) // hidden: restore or remove, not keep
	communityCall(t, app, "POST", "/admin/events/"+far+"/restore", owner, "", 204)
	communityCall(t, app, "GET", "/ev/"+far, people[0], "", 200)
	var open, audited int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM community_event_reports WHERE event_id=$1 AND state='open'`, far).Scan(&open)
	_ = db.QueryRow(ctx, `SELECT count(*) FROM admin_audit_logs WHERE action='event_restore' AND entity_id=$1`, far).Scan(&audited)
	if open != 0 || audited != 1 {
		t.Fatalf("restoring closes the reports and is recorded: open=%d audited=%d", open, audited)
	}
	if queue = communityCall(t, app, "GET", "/admin/events/reports", owner, "", 200)["items"].([]any); len(queue) != 0 {
		t.Fatalf("nothing left to review: %v", queue)
	}
	communityCall(t, app, "POST", "/ev/"+far+"/report", people[5], `{"reason":"still fake"}`, 200)
	communityCall(t, app, "POST", "/admin/events/"+far+"/remove", owner, "", 204)
	communityCall(t, app, "GET", "/ev/"+far, people[0], "", 404)
	communityCall(t, app, "POST", "/admin/events/"+partyID+"/restore", owner, "", 409) // the business cancelled it; the team cannot bring it back
	communityCall(t, app, "POST", "/admin/events/"+far+"/restore", owner, "", 204)       // a wrong removal can be undone
	communityCall(t, app, "POST", "/admin/events/"+far+"/delete", owner, "", 404)
}

func TestEventWeekendWindow(t *testing.T) {
	// Wednesday 10:00 Lagos: the coming Friday 00:00 to Monday 00:00.
	wed := time.Date(2026, 12, 23, 10, 0, 0, 0, lagos)
	from, to := eventWindow("weekend", wed)
	if from.In(lagos).Format("Mon 15:04") != "Fri 00:00" || to.In(lagos).Format("Mon 15:04") != "Mon 00:00" {
		t.Fatalf("weekday: %v %v", from.In(lagos), to.In(lagos))
	}
	// Saturday 20:00: from now to Monday 00:00.
	sat := time.Date(2026, 12, 26, 20, 0, 0, 0, lagos)
	from, to = eventWindow("weekend", sat)
	if !from.Equal(sat) || to.In(lagos).Format("Mon 2 15:04") != "Mon 28 00:00" {
		t.Fatalf("saturday: %v %v", from.In(lagos), to.In(lagos))
	}
	if f, tt := eventWindow("", wed); f != nil || tt != nil {
		t.Fatal("no window by default")
	}
}

func TestEventLink(t *testing.T) {
	good := map[string]string{"": "", "example.com": "https://example.com", " https://Shop.NG/tickets?id=4 ": "https://shop.ng/tickets?id=4", "instagram.com/fireandsand": "https://instagram.com/fireandsand"}
	for in, want := range good {
		got, err := eventLink(in)
		if err != nil || (got == nil) != (want == "") || (got != nil && *got != want) {
			t.Fatalf("%q: got %v %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"http://example.com", "javascript:alert(1)", "https://user:pass@bank.com", "https://192.168.1.1/x", "https://localhost", "ftp://x.com", "https://exa mple.com", "https://" + strings.Repeat("a", 300) + ".com"} {
		if _, err := eventLink(in); err == nil {
			t.Fatalf("%q should be refused", in)
		}
	}
}
