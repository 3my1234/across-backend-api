package controllers

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A chat notification is headed by the name the receiver knows: the business
// name when the sender is in the chat as a business, otherwise the person's name.
func TestChatSenderNameForNotifications(t *testing.T) {
	db := communityTestDB(t)
	ctx := context.Background()
	driver, customer, provider, room := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id,full_name) VALUES($1,'Pete Obaze'),($2,'Ada Customer')`, driver, customer)
	exec(`INSERT INTO provider_organizations(id,owner_user_id,business_name,verification_status) VALUES($1,$2,'Pete Drives','approved')`, provider, driver)
	exec(`INSERT INTO chat_rooms(id,kind,owner_user_id,title) VALUES($1,'town_hall',$2,'Ride')`, room, customer)
	exec(`INSERT INTO chat_participants(room_id,user_id,provider_id,role) VALUES($1,$2,$3,'provider')`, room, driver, provider)
	exec(`INSERT INTO chat_participants(room_id,user_id,role) VALUES($1,$2,'buyer')`, room, customer)
	if got := chatSenderName(ctx, db, room, driver); got != "Pete Drives" {
		t.Fatalf("business sender = %q", got)
	}
	if got := chatSenderName(ctx, db, room, customer); got != "Ada Customer" {
		t.Fatalf("customer sender = %q", got)
	}
	if got := chatSenderName(ctx, db, room, uuid.NewString()); got != "New chat message" {
		t.Fatalf("unknown sender = %q", got)
	}
}
