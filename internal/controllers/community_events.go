package controllers

import (
	"context"
	"errors"
	"log"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EventController runs Events v1 (migration 151): approved businesses post events
// with a poster and an optional video of up to two minutes; anyone can browse what is
// on; signed-in people tap "I'm going" (and get one reminder), heart and report.
// Hearts and comments reuse the advert tables with kind 'event'.
type EventController struct {
	db       *pgxpool.Pool
	comments *AdvertCommentController
}

func NewEventController(db *pgxpool.Pool, jwtSecret string) *EventController {
	return &EventController{db: db, comments: NewAdvertCommentController(db, jwtSecret)}
}

const (
	eventPageSize      = 20
	eventHideAtReports = 5
	eventNearKm        = 50.0
	eventReminderAhead = 3 * time.Hour
)

var eventCategories = map[string]bool{"party": true, "campus": true, "concert": true, "sports": true, "faith": true, "business": true, "other": true}

var lagos = func() *time.Location {
	if loc, err := time.LoadLocation("Africa/Lagos"); err == nil {
		return loc
	}
	return time.FixedZone("WAT", 3600)
}()

type communityEvent struct {
	ID                string   `json:"id"`
	ProviderID        string   `json:"provider_id"`
	BusinessName      string   `json:"business_name"`
	BusinessLogo      string   `json:"business_logo"`
	Verified          bool     `json:"verified"`
	Title             string   `json:"title"`
	Description       string   `json:"description"`
	Category          string   `json:"category"`
	StartsAt          string   `json:"starts_at"`
	EndsAt            string   `json:"ends_at"`
	Venue             string   `json:"venue"`
	City              string   `json:"city"`
	Region            string   `json:"region"`
	Campus            string   `json:"campus"`
	Latitude          *float64 `json:"latitude"`
	Longitude         *float64 `json:"longitude"`
	PriceNGN          *float64 `json:"price_ngn"`
	Free              bool     `json:"free"`
	TicketNote        string   `json:"ticket_note"`
	PosterURL         string   `json:"poster_url"`
	VideoURL          string   `json:"video_url"`
	VideoThumbnailURL string   `json:"video_thumbnail_url"`
	LinkURL           string   `json:"link_url"`
	Going             int64    `json:"going"`
	Loves             int64    `json:"loves"`
	Comments          int64    `json:"comments"`
	Status            string   `json:"status"`
	IAmGoing          bool     `json:"i_am_going"`
	Loved             bool     `json:"loved"`
	CanEdit           bool     `json:"can_edit"`
	DistanceKm        *float64 `json:"distance_km,omitempty"`
	startsAt          time.Time
}

// $1 is the viewer (” for a guest).
const eventColumns = `e.id::text,e.provider_id::text,COALESCE(o.business_name,''),COALESCE(o.logo_url,''),o.verification_status='approved',
 e.title,e.description,e.category,e.starts_at,e.ends_at,e.venue,e.city,e.region,e.campus,e.latitude,e.longitude,e.price_ngn::float8,e.ticket_note,
 e.poster_url,COALESCE(e.video_url,''),COALESCE(e.video_thumbnail_url,''),COALESCE(e.link_url,''),e.going,COALESCE(rc.loves,0),COALESCE(rc.comments,0),e.state,
 $1<>'' AND EXISTS(SELECT 1 FROM community_event_going g WHERE g.event_id=e.id AND g.user_id::text=$1),
 $1<>'' AND EXISTS(SELECT 1 FROM advert_reactions r WHERE r.kind='event' AND r.listing_id=e.id AND r.reaction='love' AND r.user_id::text=$1),
 $1<>'' AND EXISTS(SELECT 1 FROM provider_members m WHERE m.provider_id=e.provider_id AND m.user_id::text=$1 AND m.is_active)
 FROM community_events e JOIN provider_organizations o ON o.id=e.provider_id
 LEFT JOIN advert_reaction_counts rc ON rc.kind='event' AND rc.listing_id=e.id`

func scanEvents(rows pgx.Rows) ([]communityEvent, error) {
	defer rows.Close()
	items := []communityEvent{}
	for rows.Next() {
		var e communityEvent
		var ends time.Time
		if err := rows.Scan(&e.ID, &e.ProviderID, &e.BusinessName, &e.BusinessLogo, &e.Verified, &e.Title, &e.Description, &e.Category, &e.startsAt, &ends,
			&e.Venue, &e.City, &e.Region, &e.Campus, &e.Latitude, &e.Longitude, &e.PriceNGN, &e.TicketNote, &e.PosterURL, &e.VideoURL, &e.VideoThumbnailURL, &e.LinkURL,
			&e.Going, &e.Loves, &e.Comments, &e.Status, &e.IAmGoing, &e.Loved, &e.CanEdit); err != nil {
			return nil, err
		}
		e.StartsAt, e.EndsAt = e.startsAt.UTC().Format(time.RFC3339), ends.UTC().Format(time.RFC3339)
		e.Free = e.PriceNGN == nil || *e.PriceNGN == 0
		items = append(items, e)
	}
	return items, rows.Err()
}

// eventWindow turns "today" / "weekend" into a time range in Lagos time.
func eventWindow(when string, now time.Time) (from, to *time.Time) {
	local := now.In(lagos)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, lagos)
	switch when {
	case "today":
		end := midnight.AddDate(0, 0, 1)
		return &now, &end
	case "weekend":
		// Friday 00:00 to Monday 00:00 of this week (or the running weekend).
		offset := (int(time.Friday) - int(local.Weekday()) + 7) % 7
		if local.Weekday() == time.Saturday || local.Weekday() == time.Sunday {
			offset = -((int(local.Weekday()) - int(time.Friday) + 7) % 7)
		}
		start := midnight.AddDate(0, 0, offset)
		end := start.AddDate(0, 0, 3)
		if start.Before(now) {
			start = now
		}
		return &start, &end
	}
	return nil, nil
}

func eventCursor(raw string) (*time.Time, string, error) {
	if raw == "" {
		return nil, "", nil
	}
	at, id, ok := strings.Cut(raw, "_")
	parsed, err := time.Parse(time.RFC3339Nano, at)
	if !ok || err != nil || uuid.Validate(id) != nil {
		return nil, "", fiber.NewError(fiber.StatusBadRequest, "invalid cursor")
	}
	return &parsed, id, nil
}

func distanceKm(lat1, lng1, lat2, lng2 float64) float64 {
	const r = 6371.0
	dLat, dLng := (lat2-lat1)*math.Pi/180, (lng2-lng1)*math.Pi/180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return r * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// List shows what is on, soonest first: events not yet ended, optionally only today,
// this weekend, in a city, on a campus or within 50 km.
func (e *EventController) List(c *fiber.Ctx) error {
	from, to := eventWindow(c.Query("when"), time.Now())
	at, cursorID, err := eventCursor(strings.TrimSpace(c.Query("cursor")))
	if err != nil {
		return err
	}
	city, campus := strings.TrimSpace(c.Query("city")), strings.TrimSpace(c.Query("campus"))
	var lat, lng *float64
	if c.Query("lat") != "" || c.Query("lng") != "" {
		a, errA := strconv.ParseFloat(c.Query("lat"), 64)
		b, errB := strconv.ParseFloat(c.Query("lng"), 64)
		if errA != nil || errB != nil || math.Abs(a) > 90 || math.Abs(b) > 180 {
			return fiber.NewError(fiber.StatusBadRequest, "invalid location")
		}
		lat, lng = &a, &b
	}
	dLat, dLng := eventNearKm/111.0, 0.0
	if lat != nil {
		dLng = eventNearKm / (111.0 * math.Max(math.Cos(*lat*math.Pi/180), 0.05))
	}
	ctx, cancel := context.WithTimeout(c.Context(), 4*time.Second)
	defer cancel()
	rows, err := e.db.Query(ctx, `SELECT `+eventColumns+`
 WHERE e.state='live' AND e.ends_at>clock_timestamp() AND COALESCE(o.is_active,true)
 AND ($2::timestamptz IS NULL OR (e.starts_at<$3::timestamptz AND e.ends_at>$2::timestamptz))
 AND ($4::text='' OR lower(e.city)=lower($4::text)) AND ($5::text='' OR lower(e.campus)=lower($5::text))
 AND ($6::float8 IS NULL OR (e.latitude BETWEEN $6::float8-$8::float8 AND $6::float8+$8::float8 AND e.longitude BETWEEN $7::float8-$9::float8 AND $7::float8+$9::float8))
 AND ($10::timestamptz IS NULL OR (e.starts_at,e.id)>($10::timestamptz,$11::uuid))
 ORDER BY e.starts_at,e.id LIMIT $12`, e.comments.viewer(c), from, to, city, campus, lat, lng, dLat, dLng, at, nullID(cursorID), eventPageSize+1)
	if err != nil {
		log.Printf("events list failed: %v", err)
		return fiber.NewError(fiber.StatusServiceUnavailable, "Events are not available right now")
	}
	items, err := scanEvents(rows)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "Events are not available right now")
	}
	next := ""
	if len(items) > eventPageSize {
		items = items[:eventPageSize]
		last := items[len(items)-1]
		next = last.startsAt.UTC().Format(time.RFC3339Nano) + "_" + last.ID
	}
	for i := range items {
		if lat != nil && items[i].Latitude != nil {
			d := math.Round(distanceKm(*lat, *lng, *items[i].Latitude, *items[i].Longitude)*10) / 10
			items[i].DistanceKm = &d
		}
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(fiber.Map{"items": items, "next_cursor": next})
}

func (e *EventController) one(ctx context.Context, viewer, id string) (*communityEvent, error) {
	rows, err := e.db.Query(ctx, `SELECT `+eventColumns+` WHERE e.id=$2::uuid`, viewer, id)
	if err != nil {
		return nil, err
	}
	items, err := scanEvents(rows)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return &items[0], nil
}

// Get shows one event. Removed or hidden events are shown only to their business.
func (e *EventController) Get(c *fiber.Ctx) error {
	id := c.Params("id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	item, err := e.one(c.Context(), e.comments.viewer(c), id)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "This event is not available right now")
	}
	if item == nil || ((item.Status == "removed" || item.Status == "hidden") && !item.CanEdit) {
		return fiber.NewError(fiber.StatusNotFound, "This event is no longer available")
	}
	c.Set("Cache-Control", "no-store")
	return c.JSON(item)
}

type eventInput struct {
	Title             string   `json:"title"`
	Description       string   `json:"description"`
	Category          string   `json:"category"`
	StartsAt          string   `json:"starts_at"`
	EndsAt            string   `json:"ends_at"`
	Venue             string   `json:"venue"`
	City              string   `json:"city"`
	Region            string   `json:"region"`
	Campus            string   `json:"campus"`
	Latitude          *float64 `json:"latitude"`
	Longitude         *float64 `json:"longitude"`
	PriceNGN          *float64 `json:"price_ngn"`
	TicketNote        string   `json:"ticket_note"`
	PosterURL         string   `json:"poster_url"`
	VideoURL          string   `json:"video_url"`
	VideoThumbnailURL string   `json:"video_thumbnail_url"`
	LinkURL           string   `json:"link_url"`
}

type eventFields struct {
	link                                                                      *string
	title, description, category, venue, city, region, campus, ticket, poster string
	video, thumbnail                                                          *string
	starts, ends                                                              time.Time
	lat, lng, price                                                           *float64
}

func textBetween(value string, min, max int, message string) (string, error) {
	value = strings.TrimSpace(value)
	if n := utf8.RuneCountInString(value); n < min || n > max {
		return "", fiber.NewError(fiber.StatusUnprocessableEntity, message)
	}
	return value, nil
}

func (in eventInput) validate() (eventFields, error) {
	var f eventFields
	var err error
	if f.title, err = textBetween(in.Title, 3, 80, "Give the event a name of 3 to 80 characters."); err != nil {
		return f, err
	}
	if f.description, err = textBetween(in.Description, 0, 1500, "Keep the description under 1,500 characters."); err != nil {
		return f, err
	}
	if f.venue, err = textBetween(in.Venue, 2, 120, "Say where the event is (the venue)."); err != nil {
		return f, err
	}
	if f.city, err = textBetween(in.City, 2, 60, "Say which city or town the event is in."); err != nil {
		return f, err
	}
	if f.region, err = textBetween(in.Region, 0, 60, "The state name is too long."); err != nil {
		return f, err
	}
	if f.campus, err = textBetween(in.Campus, 0, 60, "The campus name is too long."); err != nil {
		return f, err
	}
	if f.ticket, err = textBetween(in.TicketNote, 0, 200, "Keep the ticket details under 200 characters."); err != nil {
		return f, err
	}
	f.category = strings.ToLower(strings.TrimSpace(in.Category))
	if f.category == "" {
		f.category = "party"
	}
	if !eventCategories[f.category] {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "Choose a type of event.")
	}
	if f.starts, err = time.Parse(time.RFC3339, in.StartsAt); err != nil {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "Choose when the event starts.")
	}
	if strings.TrimSpace(in.EndsAt) == "" {
		f.ends = f.starts.Add(6 * time.Hour)
	} else if f.ends, err = time.Parse(time.RFC3339, in.EndsAt); err != nil || !f.ends.After(f.starts) {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "The event must end after it starts.")
	}
	if f.ends.Sub(f.starts) > 14*24*time.Hour {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "An event can last up to 14 days.")
	}
	if (in.Latitude == nil) != (in.Longitude == nil) || (in.Latitude != nil && (math.Abs(*in.Latitude) > 90 || math.Abs(*in.Longitude) > 180)) {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "The event location is not valid.")
	}
	f.lat, f.lng = in.Latitude, in.Longitude
	if in.PriceNGN != nil && (*in.PriceNGN < 0 || *in.PriceNGN > 10_000_000) {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "Enter a ticket price from ₦0 to ₦10,000,000, or leave it free.")
	}
	f.price = in.PriceNGN
	if f.link, err = eventLink(in.LinkURL); err != nil {
		return f, err
	}
	f.poster = strings.TrimSpace(in.PosterURL)
	if !strings.HasPrefix(f.poster, "https://") {
		return f, fiber.NewError(fiber.StatusUnprocessableEntity, "Add a poster for the event.")
	}
	if v := strings.TrimSpace(in.VideoURL); v != "" {
		if !strings.HasPrefix(v, "https://") {
			return f, fiber.NewError(fiber.StatusUnprocessableEntity, "The video is not valid. Upload it again.")
		}
		f.video = &v
		if t := strings.TrimSpace(in.VideoThumbnailURL); strings.HasPrefix(t, "https://") {
			f.thumbnail = &t
		}
	}
	return f, nil
}

// eventRuleError turns the database's event rules into a clear message.
func eventRuleError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23514" && !strings.Contains(pg.Message, "violates") {
		return fiber.NewError(fiber.StatusUnprocessableEntity, pg.Message)
	}
	if errors.As(err, &pg) && pg.Code == "23514" {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "Some event details are not valid. Check them and try again.")
	}
	return fiber.NewError(fiber.StatusServiceUnavailable, "The event could not be saved. Please retry.")
}

func (e *EventController) providerOf(ctx context.Context, user string) (string, error) {
	var provider string
	err := e.db.QueryRow(ctx, `SELECT m.provider_id::text FROM provider_members m JOIN provider_organizations o ON o.id=m.provider_id
 WHERE m.user_id=$1::uuid AND m.is_active AND COALESCE(o.is_active,true) LIMIT 1`, user).Scan(&provider)
	return provider, err
}

// Create posts an event for the signed-in person's business.
func (e *EventController) Create(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	provider, err := e.providerOf(c.Context(), user)
	if err != nil {
		return fiber.NewError(fiber.StatusForbidden, "Only approved businesses can post events.")
	}
	var in eventInput
	if c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	f, err := in.validate()
	if err != nil {
		return err
	}
	if !f.ends.After(time.Now()) {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "This event has already ended.")
	}
	var id string
	err = e.db.QueryRow(c.Context(), `INSERT INTO community_events(provider_id,created_by,title,description,category,starts_at,ends_at,venue,city,region,campus,latitude,longitude,price_ngn,ticket_note,poster_url,video_url,video_thumbnail_url,link_url)
 VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19) RETURNING id::text`,
		provider, user, f.title, f.description, f.category, f.starts, f.ends, f.venue, f.city, f.region, f.campus, f.lat, f.lng, f.price, f.ticket, f.poster, f.video, f.thumbnail, f.link).Scan(&id)
	if err != nil {
		return eventRuleError(err)
	}
	item, err := e.one(c.Context(), user, id)
	if err != nil || item == nil {
		return fiber.ErrInternalServerError
	}
	return c.Status(fiber.StatusCreated).JSON(item)
}

// Update changes an event's details. Only its business can, and not after it ends.
func (e *EventController) Update(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	id := c.Params("id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	var in eventInput
	if c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	f, err := in.validate()
	if err != nil {
		return err
	}
	tag, err := e.db.Exec(c.Context(), `UPDATE community_events e SET title=$3,description=$4,category=$5,starts_at=$6,ends_at=$7,venue=$8,city=$9,region=$10,campus=$11,
 latitude=$12,longitude=$13,price_ngn=$14,ticket_note=$15,poster_url=$16,video_url=$17,video_thumbnail_url=$18,link_url=$19
 WHERE e.id=$1::uuid AND e.state='live' AND e.ends_at>clock_timestamp()
 AND EXISTS(SELECT 1 FROM provider_members m WHERE m.provider_id=e.provider_id AND m.user_id=$2::uuid AND m.is_active)`,
		id, user, f.title, f.description, f.category, f.starts, f.ends, f.venue, f.city, f.region, f.campus, f.lat, f.lng, f.price, f.ticket, f.poster, f.video, f.thumbnail, f.link)
	if err != nil {
		return eventRuleError(err)
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(fiber.StatusNotFound, "You can only change your own events before they end.")
	}
	item, err := e.one(c.Context(), user, id)
	if err != nil || item == nil {
		return fiber.ErrInternalServerError
	}
	return c.JSON(item)
}

// Remove takes an event down ("cancel" tells people going that it is cancelled).
func (e *EventController) Remove(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	id := c.Params("id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	state := "removed"
	if c.Query("cancel") == "1" {
		state = "cancelled"
	}
	tx, err := e.db.Begin(c.Context())
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(c.Context())
	var title string
	err = tx.QueryRow(c.Context(), `UPDATE community_events e SET state=$3,removed_reason='business'
 WHERE e.id=$1::uuid AND e.state='live'
 AND EXISTS(SELECT 1 FROM provider_members m WHERE m.provider_id=e.provider_id AND m.user_id=$2::uuid AND m.is_active) RETURNING e.title`, id, user, state).Scan(&title)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(fiber.StatusNotFound, "This event is already gone.")
	}
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if state == "cancelled" {
		if _, err = tx.Exec(c.Context(), `INSERT INTO notifications(user_id,type,title,body,data)
 SELECT g.user_id,'event_cancelled',$2,'This event has been cancelled by the organiser.',jsonb_build_object('event_id',$1::text)
 FROM community_event_going g JOIN community_events e ON e.id=g.event_id WHERE g.event_id=$1::uuid AND e.starts_at>clock_timestamp()-interval '1 day'`, id, title); err != nil {
			return fiber.ErrServiceUnavailable
		}
	}
	if err = tx.Commit(c.Context()); err != nil {
		return fiber.ErrServiceUnavailable
	}
	return c.JSON(fiber.Map{"status": state})
}

// Going adds or removes "I'm going" for the signed-in person.
func (e *EventController) Going(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	id := c.Params("id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	if c.Method() == fiber.MethodDelete {
		if _, err := e.db.Exec(c.Context(), `DELETE FROM community_event_going WHERE event_id=$1::uuid AND user_id=$2::uuid`, id, user); err != nil {
			return fiber.ErrServiceUnavailable
		}
	} else {
		// Someone who says "going" less than three hours before the start needs no reminder.
		tag, err := e.db.Exec(c.Context(), `INSERT INTO community_event_going(event_id,user_id,reminded_at)
 SELECT id,$2::uuid,CASE WHEN starts_at<=clock_timestamp()+interval '3 hours' THEN clock_timestamp() END FROM community_events WHERE id=$1::uuid AND state='live' AND ends_at>clock_timestamp() ON CONFLICT DO NOTHING`, id, user)
		if err != nil {
			return fiber.ErrServiceUnavailable
		}
		if tag.RowsAffected() == 0 {
			var live bool
			_ = e.db.QueryRow(c.Context(), `SELECT EXISTS(SELECT 1 FROM community_events WHERE id=$1::uuid AND state='live' AND ends_at>clock_timestamp())`, id).Scan(&live)
			if !live {
				return fiber.NewError(fiber.StatusNotFound, "This event has ended or was removed.")
			}
		}
	}
	var going int64
	var mine bool
	_ = e.db.QueryRow(c.Context(), `SELECT e.going,EXISTS(SELECT 1 FROM community_event_going g WHERE g.event_id=e.id AND g.user_id=$2::uuid) FROM community_events e WHERE e.id=$1::uuid`, id, user).Scan(&going, &mine)
	return c.JSON(fiber.Map{"going": going, "i_am_going": mine})
}

// MyGoing lists the upcoming events the signed-in person is going to.
func (e *EventController) MyGoing(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	rows, err := e.db.Query(c.Context(), `SELECT `+eventColumns+`
 JOIN community_event_going g ON g.event_id=e.id AND g.user_id::text=$1
 WHERE e.state IN('live','cancelled') AND e.ends_at>clock_timestamp() ORDER BY e.starts_at,e.id LIMIT 50`, user)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	items, err := scanEvents(rows)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	return c.JSON(fiber.Map{"items": items})
}

// Mine lists the business's own events, newest first, including ended ones.
func (e *EventController) Mine(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	provider, err := e.providerOf(c.Context(), user)
	if err != nil {
		return c.JSON(fiber.Map{"items": []communityEvent{}})
	}
	rows, err := e.db.Query(c.Context(), `SELECT `+eventColumns+`
 WHERE e.provider_id=$2::uuid AND e.state<>'removed' ORDER BY e.created_at DESC LIMIT 50`, user, provider)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	items, err := scanEvents(rows)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	return c.JSON(fiber.Map{"items": items})
}

// Report records a report once per person; five different people hide the event.
func (e *EventController) Report(c *fiber.Ctx) error {
	user, _ := c.Locals("user_id").(string)
	id := c.Params("id")
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	var input struct {
		Reason string `json:"reason"`
	}
	_ = c.BodyParser(&input)
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "Reported from the app"
	}
	if utf8.RuneCountInString(reason) > 300 {
		reason = string([]rune(reason)[:300])
	}
	ctx := c.Context()
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(ctx)
	var own bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM provider_members m WHERE m.provider_id=e.provider_id AND m.user_id=$2::uuid AND m.is_active)
 FROM community_events e WHERE e.id=$1::uuid FOR UPDATE`, id, user).Scan(&own)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(fiber.StatusNotFound, "This event is already gone.")
	}
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if own {
		return fiber.NewError(fiber.StatusBadRequest, "You cannot report your own event.")
	}
	if _, err = tx.Exec(ctx, `INSERT INTO community_event_reports(event_id,reporter_user_id,reason) VALUES($1::uuid,$2::uuid,$3) ON CONFLICT DO NOTHING`, id, user, reason); err != nil {
		return fiber.ErrServiceUnavailable
	}
	if _, err = tx.Exec(ctx, `UPDATE community_events SET state='hidden',removed_reason='reports' WHERE id=$1::uuid AND state='live'
 AND (SELECT count(*) FROM community_event_reports WHERE event_id=$1::uuid AND state='open')>=$2`, id, eventHideAtReports); err != nil {
		return fiber.ErrServiceUnavailable
	}
	if err = tx.Commit(ctx); err != nil {
		return fiber.ErrServiceUnavailable
	}
	return c.JSON(fiber.Map{"reported": true})
}

// RunEventReminders sends one reminder to each person going, about three hours before
// the event starts. Safe with several workers: each row is claimed once.
func RunEventReminders(ctx context.Context, db *pgxpool.Pool) (int64, error) {
	tag, err := db.Exec(ctx, `WITH due AS (
 SELECT g.event_id,g.user_id FROM community_event_going g JOIN community_events e ON e.id=g.event_id
 WHERE g.reminded_at IS NULL AND e.state='live' AND e.starts_at>clock_timestamp() AND e.starts_at<=clock_timestamp()+$1::interval
 ORDER BY e.starts_at LIMIT 500 FOR UPDATE OF g SKIP LOCKED),
marked AS (UPDATE community_event_going g SET reminded_at=clock_timestamp() FROM due WHERE g.event_id=due.event_id AND g.user_id=due.user_id RETURNING g.event_id,g.user_id)
INSERT INTO notifications(user_id,type,title,body,data)
SELECT m.user_id,'event_reminder',e.title,'Starts at '||ltrim(to_char(e.starts_at AT TIME ZONE 'Africa/Lagos','HH12:MI AM'),'0')||' at '||e.venue,jsonb_build_object('event_id',e.id::text)
FROM marked m JOIN community_events e ON e.id=m.event_id`, eventReminderAhead.String())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// eventLink checks the organiser's optional link: a real https web address, no hidden
// login in it, no bare IP address. "example.com/tickets" becomes "https://example.com/tickets".
func eventLink(raw string) (*string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	bad := fiber.NewError(fiber.StatusUnprocessableEntity, "The link is not valid. Use a web address like https://yoursite.com")
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 300 || strings.ContainsAny(raw, " \t\n<>\"") {
		return nil, bad
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fiber.NewError(fiber.StatusUnprocessableEntity, "Use a secure link that starts with https://")
	}
	host := strings.ToLower(u.Hostname())
	if u.User != nil || host == "" || !strings.Contains(host, ".") || net.ParseIP(host) != nil || strings.HasSuffix(host, ".") {
		return nil, bad
	}
	u.Scheme, u.Host = "https", strings.ToLower(u.Host)
	clean := u.String()
	return &clean, nil
}
