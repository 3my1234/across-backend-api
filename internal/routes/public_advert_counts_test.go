package routes

import (
	"net/http/httptest"
	"testing"

	"across/backend/internal/config"
	"github.com/gofiber/fiber/v2"
)

// The app asks for live advert numbers without a session (guests see counts too), so
// the route must not sit behind the signed-in group.
func TestAdvertCountsArePublic(t *testing.T) {
	app := fiber.New()
	Register(app, nil, nil, nil, config.Config{})
	found := false
	for _, stack := range app.Stack() {
		for _, route := range stack {
			if route.Method == "GET" && route.Path == "/api/v1/adverts/counts" {
				route.Handlers[len(route.Handlers)-1] = func(c *fiber.Ctx) error { return c.SendStatus(204) }
				found = true
			}
		}
	}
	if !found {
		t.Fatal("advert counts route missing")
	}
	resp, err := app.Test(httptest.NewRequest("GET", "/api/v1/adverts/counts?items=product:x", nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("advert counts demanded a session: %d", resp.StatusCode)
	}
}
