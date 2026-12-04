package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

// GIF memes in chats come from GIPHY, like TikTok's GIF button. GIPHY's terms ask apps
// to show GIFs from GIPHY's own links, so a message keeps the GIF's GIPHY id and links,
// never a copy. The API key stays on the server; the app only talks to ATL.

var (
	giphyBaseURL = "https://api.giphy.com/v1/gifs"
	giphyClient  = &http.Client{Timeout: 6 * time.Second}
	giphyIDShape = regexp.MustCompile(`^[A-Za-z0-9]{4,40}$`)
	gifCache     = struct {
		sync.Mutex
		items map[string]gifCacheEntry
	}{items: map[string]gifCacheEntry{}}
)

// GIFs rated G, PG or PG-13 only (no R), as TikTok-style apps do.
const giphyRating = "pg-13"

type chatGif struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	WebP   string `json:"webp,omitempty"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type gifCacheEntry struct {
	at   time.Time
	body []byte
}

type giphyImage struct {
	URL    string `json:"url"`
	WebP   string `json:"webp"`
	Width  string `json:"width"`
	Height string `json:"height"`
}

type giphyItem struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Rating string `json:"rating"`
	Images struct {
		FixedWidth           giphyImage `json:"fixed_width"`
		FixedWidthDownsample giphyImage `json:"fixed_width_downsampled"`
	} `json:"images"`
}

func giphyHost(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "giphy.com" || strings.HasSuffix(host, ".giphy.com")
}

func (item giphyItem) gif() (chatGif, bool) {
	image := item.Images.FixedWidth
	width, _ := strconv.Atoi(image.Width)
	height, _ := strconv.Atoi(image.Height)
	if !giphyIDShape.MatchString(item.ID) || !giphyHost(image.URL) || width <= 0 || height <= 0 || width > 2000 || height > 2000 {
		return chatGif{}, false
	}
	switch strings.ToLower(item.Rating) {
	case "g", "pg", "pg-13", "y":
	default:
		return chatGif{}, false
	}
	gif := chatGif{ID: item.ID, Title: strings.TrimSpace(item.Title), URL: image.URL, Width: width, Height: height}
	if len([]rune(gif.Title)) > 120 {
		gif.Title = string([]rune(gif.Title)[:120])
	}
	if giphyHost(image.WebP) {
		gif.WebP = image.WebP
	}
	return gif, true
}

func giphyGet(ctx context.Context, path string, query url.Values) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, giphyBaseURL+path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	response, err := giphyClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, fiber.NewError(502, "GIFs are not available right now. Please try again.")
	}
	var body json.RawMessage
	if err = json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body, nil
}

// ChatGifs searches GIFs (or shows trending ones when the search is empty).
// GET /chat/gifs?q=&offset=
func (m *ProviderMarketplaceController) ChatGifs(c *fiber.Ctx) error {
	c.Set("Cache-Control", "private, no-store")
	if m.cfg.GiphyAPIKey == "" {
		return c.JSON(fiber.Map{"available": false, "items": []chatGif{}, "next_offset": 0})
	}
	q := strings.TrimSpace(c.Query("q"))
	if len([]rune(q)) > 50 {
		q = string([]rune(q)[:50])
	}
	offset := c.QueryInt("offset", 0)
	if offset < 0 || offset > 500 {
		offset = 0
	}
	query := url.Values{"api_key": {m.cfg.GiphyAPIKey}, "limit": {"24"}, "offset": {strconv.Itoa(offset)}, "rating": {giphyRating}}
	path := "/trending"
	if q != "" {
		path = "/search"
		query.Set("q", q)
		query.Set("lang", "en")
	}
	key := path + "|" + strings.ToLower(q) + "|" + strconv.Itoa(offset)
	gifCache.Lock()
	cached, ok := gifCache.items[key]
	gifCache.Unlock()
	var raw []byte
	if ok && time.Since(cached.at) < 10*time.Minute {
		raw = cached.body
	} else {
		body, err := giphyGet(c.Context(), path, query)
		if err != nil {
			return fiber.NewError(502, "GIFs are not available right now. Please try again.")
		}
		raw = body
		gifCache.Lock()
		if len(gifCache.items) > 500 {
			gifCache.items = map[string]gifCacheEntry{}
		}
		gifCache.items[key] = gifCacheEntry{at: time.Now(), body: body}
		gifCache.Unlock()
	}
	var result struct {
		Data       []giphyItem `json:"data"`
		Pagination struct {
			Count  int `json:"count"`
			Offset int `json:"offset"`
			Total  int `json:"total_count"`
		} `json:"pagination"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return fiber.NewError(502, "GIFs are not available right now. Please try again.")
	}
	items := make([]chatGif, 0, len(result.Data))
	for _, item := range result.Data {
		if gif, ok := item.gif(); ok {
			items = append(items, gif)
		}
	}
	next := offset + len(result.Data)
	if len(result.Data) == 0 || (result.Pagination.Total > 0 && next >= result.Pagination.Total) || next > 500 {
		next = 0
	}
	return c.JSON(fiber.Map{"available": true, "items": items, "next_offset": next})
}

// resolveChatGif looks the GIF up on GIPHY by id, so a message can only carry a real,
// allowed GIPHY GIF (never a link someone typed in).
func (m *ProviderMarketplaceController) resolveChatGif(ctx context.Context, id string) (*chatGif, error) {
	if !giphyIDShape.MatchString(id) {
		return nil, fiber.NewError(422, "Choose a GIF from the GIF list")
	}
	if m.cfg.GiphyAPIKey == "" {
		return nil, fiber.NewError(503, "GIFs are not available right now")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	raw, err := giphyGet(ctx, "/"+id, url.Values{"api_key": {m.cfg.GiphyAPIKey}})
	if err != nil {
		return nil, fiber.NewError(502, "Could not get that GIF. Please try again.")
	}
	var result struct {
		Data giphyItem `json:"data"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Data.ID != id {
		return nil, fiber.NewError(422, "That GIF is no longer available. Choose another one.")
	}
	gif, ok := result.Data.gif()
	if !ok {
		return nil, fiber.NewError(422, "That GIF can't be sent. Choose another one.")
	}
	return &gif, nil
}

func chatGifJSON(gif *chatGif) any {
	if gif == nil {
		return nil
	}
	raw, _ := json.Marshal(gif)
	return string(raw)
}
