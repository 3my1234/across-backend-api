package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"across/backend/internal/config"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

func fakeGiphy(t *testing.T) (*httptest.Server, *int) {
	calls := 0
	item := func(id, rating, host string) map[string]any {
		return map[string]any{"id": id, "title": "Funny " + id, "rating": rating, "images": map[string]any{
			"fixed_width": map[string]any{"url": "https://" + host + "/media/" + id + "/200w.gif", "webp": "https://" + host + "/media/" + id + "/200w.webp", "width": "200", "height": "150"}}}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("api_key") != "test-key" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Query().Get("rating") != "" && r.URL.Query().Get("rating") != "pg-13" {
			t.Errorf("rating filter %q", r.URL.Query().Get("rating"))
		}
		var body any
		switch r.URL.Path {
		case "/search", "/trending":
			body = map[string]any{"data": []any{item("goodOne1", "g", "media1.giphy.com"), item("rudeOne2", "r", "media1.giphy.com"), item("elsewhere3", "g", "evil.example.com")}, "pagination": map[string]any{"total_count": 3, "count": 3, "offset": 0}}
		case "/goodOne1":
			body = map[string]any{"data": item("goodOne1", "pg", "media2.giphy.com")}
		case "/rudeOne2":
			body = map[string]any{"data": item("rudeOne2", "r", "media2.giphy.com")}
		default:
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(body)
	}))
	return server, &calls
}

// GIF search keeps the key on the server, drops R-rated and non-GIPHY GIFs, and a chat
// message can carry only a real GIPHY GIF looked up by id.
func TestChatGifsSearchAndSend(t *testing.T) {
	server, calls := fakeGiphy(t)
	defer server.Close()
	old := giphyBaseURL
	giphyBaseURL = server.URL
	defer func() { giphyBaseURL = old }()
	gifCache.Lock()
	gifCache.items = map[string]gifCacheEntry{}
	gifCache.Unlock()

	off := &ProviderMarketplaceController{}
	plain := fiber.New()
	plain.Get("/gifs", off.ChatGifs)
	if got := communityCall(t, plain, "GET", "/gifs?q=lol", "", "", 200); got["available"] != false {
		t.Fatal("without a key GIFs must say unavailable", got)
	}

	db := communityTestDB(t)
	defer db.Close()
	ctx := context.Background()
	actor := uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO users(id,full_name) VALUES($1,'Buyer')`, actor); err != nil {
		t.Fatal(err)
	}
	s := &CommunityController{db: db, market: &ProviderMarketplaceController{db: db, cfg: config.Config{GiphyAPIKey: "test-key"}}}
	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error { c.Locals("user_id", c.Get("Actor")); return c.Next() })
	app.Get("/gifs", s.market.ChatGifs)
	app.Post("/hall", s.HallCreate)
	app.Get("/rooms/:conversation_id/messages", s.Messages)
	app.Post("/rooms/:conversation_id/messages", s.Send)
	app.Post("/statuses", s.CreateStatus)

	found := communityCall(t, app, "GET", "/gifs?q=lol", actor, "", 200)
	items := found["items"].([]any)
	if found["available"] != true || len(items) != 1 || items[0].(map[string]any)["id"] != "goodOne1" {
		t.Fatal("only allowed GIPHY GIFs are listed", found)
	}
	before := *calls
	communityCall(t, app, "GET", "/gifs?q=LOL", actor, "", 200)
	if *calls != before {
		t.Fatal("repeat searches should come from the short cache")
	}
	if encoded := fmt.Sprint(found); strings.Contains(encoded, "test-key") {
		t.Fatal("key leaked to the app")
	}

	room := communityCall(t, app, "POST", "/hall", actor, fmt.Sprintf(`{"client_request_id":%q,"message":"Need a plumber in Wuse"}`, uuid.NewString()), 201)["id"].(string)
	send := func(body string, want int) map[string]any {
		t.Helper()
		return communityCall(t, app, "POST", "/rooms/"+room+"/messages", actor, body, want)
	}
	send(fmt.Sprintf(`{"client_message_id":%q,"gif_id":"rudeOne2"}`, uuid.NewString()), 422)
	send(fmt.Sprintf(`{"client_message_id":%q,"gif_id":"../../etc"}`, uuid.NewString()), 422)
	send(fmt.Sprintf(`{"client_message_id":%q,"gif_id":"goodOne1","location":{"latitude":9.07,"longitude":7.49,"label":"Here"}}`, uuid.NewString()), 422)
	sent := send(fmt.Sprintf(`{"client_message_id":%q,"gif_id":"goodOne1"}`, uuid.NewString()), 201)
	gif, _ := sent["gif"].(map[string]any)
	if sent["body"] != "GIF" || gif["url"] != "https://media2.giphy.com/media/goodOne1/200w.gif" {
		t.Fatal("GIF message", sent)
	}
	// Emojis go through untouched.
	send(fmt.Sprintf(`{"client_message_id":%q,"message":"😂🔥🙏🏾 deal!"}`, uuid.NewString()), 201)
	history := communityCall(t, app, "GET", "/rooms/"+room+"/messages", actor, "", 200)
	encoded, _ := json.Marshal(history)
	if !strings.Contains(string(encoded), "media2.giphy.com/media/goodOne1/200w.webp") || !strings.Contains(string(encoded), "😂🔥🙏🏾 deal!") {
		t.Fatal("history keeps GIFs and emojis", string(encoded))
	}
	communityCall(t, app, "POST", "/statuses", actor, fmt.Sprintf(`{"client_message_id":%q,"gif_id":"goodOne1"}`, uuid.NewString()), 422)
}
