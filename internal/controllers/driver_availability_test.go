package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDriverAvailabilityPrivacyExpiryAndRevocation(t *testing.T) {
	db := communityTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(ctx, `ALTER TABLE provider_listings ADD COLUMN description text DEFAULT '',ADD COLUMN price numeric,ADD COLUMN currency_code text DEFAULT 'NGN',ADD COLUMN pricing_unit text DEFAULT 'ride';`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `CREATE TABLE provider_verification_documents(provider_id uuid,document_type text,status text,id uuid DEFAULT gen_random_uuid(),document_url text DEFAULT '',created_at timestamptz DEFAULT now());`); err != nil {
		t.Fatal(err)
	}
	driverSQL, e := os.ReadFile("../../migrations/096_driver_documents.sql")
	if e != nil {
		t.Fatal(e)
	}
	if _, err = db.Exec(ctx, string(driverSQL)); err != nil {
		t.Fatal(err)
	}
	owner, outsider, provider, listing := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users(id,full_name) VALUES($1,'Driver'),($2,'Customer')`, []any{owner, outsider}},
		{`INSERT INTO provider_organizations(id,owner_user_id,business_name,verification_status)VALUES($1,$2,'Local driver','approved')`, []any{provider, owner}},
		{`INSERT INTO provider_members VALUES($1,$2,'owner',true)`, []any{provider, owner}},
		{`INSERT INTO provider_verification_documents SELECT $1,kind,'approved' FROM unnest(ARRAY['drivers_license','driver_vehicle','driver_plate']) kind`, []any{provider}},
		{`INSERT INTO provider_listings(id,provider_id,title,status,category)VALUES($1,$2,'Local ride','approved','Independent driver')`, []any{listing, provider}},
	} {
		if _, err = db.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatal(err)
		}
	}
	// Drivers approved before vehicle details existed keep going online (grace).
	vehicleSQL, e := os.ReadFile("../../migrations/144_driver_vehicle_details.sql")
	if e != nil {
		t.Fatal(e)
	}
	if _, err = db.Exec(ctx, string(vehicleSQL)); err != nil {
		t.Fatal(err)
	}
	// Nearby transport presence requires paid access even though ordinary free
	// service listings remain available in the normal marketplace.
	plan, sub := uuid.NewString(), uuid.NewString()
	if _, err = db.Exec(ctx, `INSERT INTO provider_subscription_plans(id,code,listing_limit)VALUES($1,'provider-diamond',40)`, plan); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `INSERT INTO provider_subscriptions(id,provider_id,plan_id,status,starts_at,current_period_end)VALUES($1,$2,$3,'active',now()-interval '1 day',now()+interval '1 month')`, sub, provider, plan); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `INSERT INTO provider_subscription_payments VALUES($1,500,'NGN')`, sub); err != nil {
		t.Fatal(err)
	}
	market := &ProviderMarketplaceController{db: db}
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error { c.Locals("user_id", c.Get("Actor")); return c.Next() })
	app.Put("/availability", market.DriverAvailability)
	app.Delete("/availability", market.DriverAvailability)
	app.Get("/nearby", market.NearbyDrivers)
	app.Get("/vehicle", market.MyVehicle)
	app.Put("/vehicle", market.MyVehicle)
	app.Use("/admin", func(c *fiber.Ctx) error { c.Locals("admin_id", uuid.NewString()); return c.Next() })
	app.Patch("/admin/:provider_id/vehicle", market.AdminVehicle)
	payload := func(lat float64, at time.Time) string {
		return fmt.Sprintf(`{"listing_id":%q,"latitude":%v,"longitude":7.45,"accuracy_m":20,"captured_at":%q}`, listing, lat, at.Format(time.RFC3339Nano))
	}
	communityCall(t, app, "PUT", "/availability", outsider, payload(9.08, time.Now()), 403)
	communityCall(t, app, "PUT", "/availability", owner, payload(91, time.Now()), 422)
	communityCall(t, app, "PUT", "/availability", owner, payload(9.08, time.Now().Add(-5*time.Minute)), 422)
	communityCall(t, app, "PUT", "/availability", owner, payload(9.08, time.Now()), 200)
	read := func(want int) {
		t.Helper()
		result := communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451", outsider, "", 200)
		if len(result["items"].([]any)) != want {
			t.Fatalf("nearby wanted %d: %#v", want, result)
		}
		encoded, _ := json.Marshal(result)
		if strings.Contains(string(encoded), "latitude") || strings.Contains(string(encoded), "longitude") || strings.Contains(string(encoded), "accuracy_m") {
			t.Fatal("exact coordinates leaked", string(encoded))
		}
	}
	read(1)
	secondOwner, secondProvider, secondListing, secondSub := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users(id,full_name)VALUES($1,'Closer courier')`, []any{secondOwner}},
		{`INSERT INTO provider_organizations(id,owner_user_id,business_name,verification_status)VALUES($1,$2,'Closer transport','approved')`, []any{secondProvider, secondOwner}},
		{`INSERT INTO provider_members VALUES($1,$2,'owner',true)`, []any{secondProvider, secondOwner}},
		{`INSERT INTO provider_verification_documents SELECT $1,kind,'approved' FROM unnest(ARRAY['drivers_license','driver_vehicle','driver_plate']) kind`, []any{secondProvider}},
		{`INSERT INTO provider_subscriptions(id,provider_id,plan_id,status,starts_at,current_period_end)VALUES($1,$2,$3,'active',now()-interval '1 day',now()+interval '1 month')`, []any{secondSub, secondProvider, plan}},
		{`INSERT INTO provider_subscription_payments VALUES($1,500,'NGN')`, []any{secondSub}},
		{`INSERT INTO provider_listings(id,provider_id,title,status,category)VALUES($1,$2,'Closer ride','approved','Private driver and chauffeur')`, []any{secondListing, secondProvider}},
	} {
		if _, err = db.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	closePayload := fmt.Sprintf(`{"listing_id":%q,"latitude":9.08099,"longitude":7.451,"accuracy_m":20,"captured_at":%q}`, secondListing, time.Now().Format(time.RFC3339Nano))
	// A new driver adds vehicle details before going online; customers see them only once approved.
	if got := communityCall(t, app, "GET", "/vehicle", secondOwner, "", 200); got["vehicle"] != nil || got["required_to_go_online"] != true {
		t.Fatal("new driver has no details yet", got)
	}
	communityCall(t, app, "PUT", "/availability", secondOwner, closePayload, 403) // vehicle details missing
	communityCall(t, app, "PUT", "/vehicle", secondOwner, `{"vehicle_type":"boat","make_model":"Toyota Sienna","colour":"Silver","plate_number":"ABC 123 DE"}`, 422)
	communityCall(t, app, "PUT", "/vehicle", secondOwner, `{"vehicle_type":"minivan","make_model":"Toyota Sienna","colour":"Silver","plate_number":"abc!!"}`, 422)
	if got := communityCall(t, app, "PUT", "/vehicle", secondOwner, `{"vehicle_type":"minivan","make_model":" Toyota   Sienna ","colour":"Silver","plate_number":"abc 123  de"}`, 200)["vehicle"].(map[string]any); got["plate_number"] != "ABC 123 DE" || got["make_model"] != "Toyota Sienna" || got["status"] != "pending" {
		t.Fatal("details tidied and waiting for review", got)
	}
	communityCall(t, app, "PUT", "/availability", secondOwner, closePayload, 200)
	pending := communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451", outsider, "", 200)["items"].([]any)[0].(map[string]any)
	if pending["vehicle"] != nil || pending["vehicle_status"] != "pending" || pending["distance_km"].(float64) != 0 || pending["distance_approximate"] != false {
		t.Fatal("unchecked details hidden, distance to 100 m", pending)
	}
	communityCall(t, app, "PATCH", "/admin/"+secondProvider+"/vehicle", "", `{"status":"rejected"}`, 422)
	communityCall(t, app, "PATCH", "/admin/"+secondProvider+"/vehicle", "", `{"status":"approved"}`, 200)
	approved := communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451", outsider, "", 200)["items"].([]any)[0].(map[string]any)
	if v, ok := approved["vehicle"].(map[string]any); !ok || v["vehicle_type"] != "minivan" || v["plate_number"] != "ABC 123 DE" || v["colour"] != "Silver" {
		t.Fatal("approved details shown", approved)
	}
	if old := communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451", outsider, "", 200)["items"].([]any)[1].(map[string]any); old["vehicle_status"] != "missing" || old["vehicle"] != nil {
		t.Fatal("earlier driver stays visible without details", old)
	}
	ordered := communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451", outsider, "", 200)["items"].([]any)
	if len(ordered) != 2 || ordered[0].(map[string]any)["id"] != secondListing {
		t.Fatal("current GPS proximity order lost", ordered)
	}
	communityCall(t, app, "PUT", "/availability", owner, closePayload, 403)
	communityCall(t, app, "DELETE", "/availability", secondOwner, "", 204)
	communityCall(t, app, "PUT", "/availability", owner, payload(9.08, time.Now()), 429)
	scoped := communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451&kind=passenger", outsider, "", 200)
	if len(scoped["items"].([]any)) != 1 {
		t.Fatal("passenger category missing", scoped)
	}
	first := scoped["items"].([]any)[0].(map[string]any)
	if first["fresh_for_seconds"].(float64) <= 0 || first["location_updated_at"] == nil {
		t.Fatal("freshness missing", first)
	}
	if len(communityCall(t, app, "GET", "/nearby?latitude=9.081&longitude=7.451&kind=courier", outsider, "", 200)["items"].([]any)) != 0 {
		t.Fatal("driver shown as courier")
	}
	if _, err = db.Exec(ctx, `ALTER TABLE provider_listings ADD COLUMN latitude numeric DEFAULT 9.2,ADD COLUMN longitude numeric DEFAULT 7.4`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, `UPDATE provider_driver_presence SET updated_at=now()-interval '11 seconds'`); err != nil {
		t.Fatal(err)
	}
	communityCall(t, app, "PUT", "/availability", owner, payload(9.5, time.Now()), 200)
	read(0)
	far := communityCall(t, app, "GET", "/nearby?latitude=9.501&longitude=7.451", outsider, "", 200)
	if len(far["items"].([]any)) != 1 {
		t.Fatal("current GPS not used", far)
	}
	var base float64
	if err = db.QueryRow(ctx, `SELECT latitude::float8 FROM provider_listings WHERE id=$1::uuid`, listing).Scan(&base); err != nil || base != 9.2 {
		t.Fatal("base location overwritten", base, err)
	}
	if _, err = db.Exec(ctx, `UPDATE provider_listings SET category='Dispatch riding'`); err != nil {
		t.Fatal(err)
	}
	courier := communityCall(t, app, "GET", "/nearby?latitude=9.501&longitude=7.451&kind=courier", outsider, "", 200)
	if len(courier["items"].([]any)) != 1 {
		t.Fatal("existing courier taxonomy omitted", courier)
	}
	if _, err = db.Exec(ctx, `UPDATE provider_subscriptions SET current_period_end=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if len(communityCall(t, app, "GET", "/nearby?latitude=9.501&longitude=7.451", outsider, "", 200)["items"].([]any)) != 0 {
		t.Fatal("expired paid access shown nearby")
	}
	communityCall(t, app, "PUT", "/availability", owner, payload(9.5, time.Now()), 403)
	if _, err = db.Exec(ctx, `UPDATE provider_subscriptions SET current_period_end=now()+interval '1 month';UPDATE provider_listings SET category='Independent driver'`); err != nil {
		t.Fatal(err)
	}

	if _, err = db.Exec(ctx, `UPDATE provider_driver_presence SET expires_at=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	read(0)
	var removed int
	if err = db.QueryRow(ctx, `SELECT purge_expired_driver_presence(1000)`).Scan(&removed); err != nil || removed != 1 {
		t.Fatal("expired exact position not purged", removed, err)
	}
	communityCall(t, app, "PUT", "/availability", owner, payload(9.08, time.Now()), 200)
	if _, err = db.Exec(ctx, `UPDATE provider_organizations SET verification_status='rejected'`); err != nil {
		t.Fatal(err)
	}
	read(0)
	communityCall(t, app, "PUT", "/availability", owner, payload(9.08, time.Now()), 403)
	communityCall(t, app, "DELETE", "/availability", owner, "", 204)
	read(0)
}

func TestCommunityLocationPinsPrivateAndIdempotent(t *testing.T) {
	db := communityTestDB(t)
	ctx := context.Background()
	app := communityApp(db)
	buyer, peer, outsider, room := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name)VALUES($1,'Buyer'),($2,'Driver'),($3,'Observer')`, buyer, peer, outsider); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO chat_rooms(id,kind,owner_user_id,title,direct_low,direct_high)VALUES($1,'direct',$2,'Ride',LEAST($2::uuid,$3::uuid),GREATEST($2::uuid,$3::uuid))`, room, buyer, peer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO chat_participants(room_id,user_id,role)VALUES($1,$2,'member'),($1,$3,'member')`, room, buyer, peer); err != nil {
		t.Fatal(err)
	}
	client := uuid.NewString()
	body := `{"location":{"latitude":9.08,"longitude":7.45,"accuracy_m":20},"client_message_id":"` + client + `"}`
	sent := communityCall(t, app, "POST", "/rooms/"+room+"/messages", buyer, body, 201)
	retry := communityCall(t, app, "POST", "/rooms/"+room+"/messages", buyer, body, 201)
	if retry["id"] != sent["id"] || sent["location"] == nil {
		t.Fatal("pin lost or duplicate", sent, retry)
	}
	communityCall(t, app, "POST", "/rooms/"+room+"/messages", buyer, strings.Replace(body, "9.08", "9.09", 1), 409)
	communityCall(t, app, "POST", "/rooms/"+room+"/messages", buyer, `{"location":{"latitude":91,"longitude":7}}`, 422)
	communityCall(t, app, "GET", "/rooms/"+room+"/messages", outsider, "", 403)
	history := communityCall(t, app, "GET", "/rooms/"+room+"/messages", peer, "", 200)
	if history["items"].([]any)[0].(map[string]any)["location"] == nil {
		t.Fatal("pin missing in history")
	}
}
