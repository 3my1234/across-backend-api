package controllers

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// Requests carry one ready video, at most 3 are open per person, and phone numbers stay out.
func TestTownHallVideoOpenLimitAndPhoneNumbers(t *testing.T) {
	db := communityTestDB(t)
	defer db.Close()
	ctx := context.Background()
	actor, other := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name) VALUES($1,'Buyer'),($2,'Other')`, actor, other); err != nil {
		t.Fatal(err)
	}
	app := communityApp(db)
	post := func(who, text, video string, want int) map[string]any {
		t.Helper()
		body := fmt.Sprintf(`{"client_request_id":%q,"message":%q,"video_key":%q}`, uuid.NewString(), text, video)
		return communityCall(t, app, "POST", "/hall", who, body, want)
	}
	post(actor, "Call me on 0803 123 4567 for the job", "", 422)
	post(actor, "My number is +2348031234567", "", 422)

	// A ready video of mine attaches; someone else's, or an unfinished one, does not.
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO town_hall_video_uploads(key,user_id,stream_uid,state,url,thumbnail_url,expires_at) VALUES('hall/a/1',$1,'uid1','complete','https://customer-x.cloudflarestream.com/v/manifest/video.m3u8','https://customer-x.cloudflarestream.com/v/thumb.jpg',now()+interval '4 hours'),('hall/a/2',$1,'uid2','processing','','',now()+interval '4 hours'),('hall/b/1',$2,'uid3','complete','https://x/b.m3u8','',now()+interval '4 hours')`, actor, other)
	post(actor, "My sink is leaking under the cabinet", "hall/b/1", 422)
	post(actor, "My sink is leaking under the cabinet", "hall/a/2", 422)
	created := post(actor, "My sink is leaking under the cabinet", "hall/a/1", 201)
	detail := communityCall(t, app, "GET", "/hall/"+created["id"].(string), actor, "", 200)
	if detail["video_url"] != "https://customer-x.cloudflarestream.com/v/manifest/video.m3u8" || detail["video_thumbnail_url"] == "" {
		t.Fatal("video shows on the request", detail)
	}
	post(actor, "Another request with the same video", "hall/a/1", 422) // a video is used once

	// Two more open requests are fine; the fourth waits for one to end.
	second := post(actor, "Need a cake for Saturday", "", 201)
	post(actor, "Need a driver to Garki", "", 201)
	post(actor, "Need a tailor", "", 409)
	post(other, "Need a tailor", "", 201) // the limit is per person
	exec(`UPDATE chat_rooms SET state='closed' WHERE id=$1::uuid`, second["id"])
	post(actor, "Need a tailor", "", 201)
}

func TestTownHallPhoneNumberCheck(t *testing.T) {
	for text, want := range map[string]bool{
		"call 08031234567":          true,
		"0803-123-4567 please":      true,
		"+234 803 123 4567":         true,
		"I need 50 bags of rice":    false,
		"budget 48,500 naira":       false,
		"Plot 1234567 Wuse 2 Abuja": false,
	} {
		if hallTextHasPhone(text) != want {
			t.Errorf("%q: want %v", text, want)
		}
	}
}
