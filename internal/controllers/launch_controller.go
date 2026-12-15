package controllers

import (
	"context"
	"fmt"
	"time"

	"across/backend/internal/traffic"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
)

// LaunchController is the super admin's switchboard: the free launch, and how ATL
// protects itself when it is busy. Every change is written to the audit log.
type LaunchController struct{ db *pgxpool.Pool }

func NewLaunchController(db *pgxpool.Pool) *LaunchController { return &LaunchController{db: db} }

// Businesses were promised at least this much warning before anything costs money.
const launchNotice = 30 * 24 * time.Hour

func launchCheckoutBlocked() error {
	if traffic.Now().Launch.CheckoutPaused(time.Now()) {
		return fiber.NewError(409, "ATL Xpres is free for every approved business during our launch, so there is nothing to pay. We will tell you at least 30 days before plans open.")
	}
	return nil
}

// launchAccess: apps already on people's phones decide "can go online" and "has a plan"
// from the subscription record, so an approved business without its own plan is shown
// the free launch as active access. With no end date it shows the 30 days' notice we
// promise, which keeps moving forward. Nil means: show the real record.
func launchAccess(l traffic.Launch, approved bool, status string, end *time.Time, now time.Time) *time.Time {
	if !l.Active || !approved || (status == "active" && end != nil && end.After(now)) {
		return nil
	}
	if l.EndsAt != nil {
		return l.EndsAt
	}
	until := now.Add(launchNotice)
	return &until
}

// Features lists the switches the app reads, so behaviour can change without a new build.
func Features(flights bool) fiber.Handler {
	return func(c *fiber.Ctx) error {
		now := traffic.Now()
		c.Set("Cache-Control", "public, max-age=60")
		return c.JSON(fiber.Map{"flights": flights, "free_launch": now.Launch, "slowdown": now.Slowdown, "videos": now.VideoMode})
	}
}

func (l *LaunchController) Status(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.UserContext(), 5*time.Second)
	defer cancel()
	var raw []byte
	err := l.db.QueryRow(ctx, `SELECT jsonb_build_object(
 'launch',to_jsonb(p)-'singleton'||jsonb_build_object('active',EXISTS(SELECT 1 FROM active_launch)),
 'load',to_jsonb(s)-'singleton'||jsonb_build_object('percent_full',round(s.requests_per_second/s.capacity_rps*100),'percent_video',CASE WHEN s.monthly_video_minutes>0 THEN round(s.video_minutes/s.monthly_video_minutes*100) ELSE 100 END,
  'fresh',COALESCE(s.measured_at>now()-interval '3 minutes',false)),
 'approved_businesses',(SELECT count(*) FROM provider_organizations WHERE is_active AND verification_status='approved'),
 'waiting',(SELECT count(*) FROM launch_waitlist WHERE NOT approved AND source='busy_queue'))
 FROM launch_program p CROSS JOIN service_load s`).Scan(&raw)
	if err != nil {
		return fiber.NewError(503, "The launch settings could not be loaded. Please retry.")
	}
	c.Set("Cache-Control", "private, no-store")
	return c.Type("json").Send(raw)
}

func (l *LaunchController) SetLaunch(c *fiber.Ctx) error {
	var in struct {
		Action  string     `json:"action"`
		EndsAt  *time.Time `json:"ends_at"`
		Confirm string     `json:"confirm"`
		Posts   int        `json:"post_limit"`
		Images  int        `json:"max_images"`
		Videos  int        `json:"videos_per_listing"`
		Live    int        `json:"max_provider_videos"`
		Seconds int        `json:"video_seconds"`
		Daily   int        `json:"daily_videos"`
		Rooms   int        `json:"town_hall_rooms"`
	}
	if len(c.Body()) > 4096 || c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	query, args := "", []any{}
	switch in.Action {
	case "start":
		// Starting again while it runs only clears a planned end.
		query = `UPDATE launch_program SET starts_at=CASE WHEN EXISTS(SELECT 1 FROM active_launch) THEN starts_at ELSE now() END,enabled=true,ends_at=NULL,updated_at=now()`
	case "schedule_end":
		// A minute of slack so "30 days from now" typed on a slow line still passes.
		if in.EndsAt == nil || in.EndsAt.Before(time.Now().Add(launchNotice-time.Minute)) {
			return fiber.NewError(422, "Choose an end date at least 30 days from now, so businesses get fair notice.")
		}
		query, args = `UPDATE launch_program SET ends_at=$1,updated_at=now() WHERE EXISTS(SELECT 1 FROM active_launch)`, []any{*in.EndsAt}
	case "end_now":
		if in.Confirm != "END NOW" {
			return fiber.NewError(422, "Type END NOW to stop the free launch immediately. Businesses without a plan will show only 1 listing, and drivers without a plan cannot go online.")
		}
		query = `UPDATE launch_program SET enabled=false,ends_at=NULL,updated_at=now()`
	case "limits":
		if in.Posts < 1 || in.Posts > 100 || in.Images < 1 || in.Images > 12 || in.Videos < 0 || in.Videos > 5 || in.Live < 0 || in.Live > 100 || in.Seconds < 5 || in.Seconds > 180 || in.Daily < 1 || in.Daily > 50 || in.Rooms < 0 || in.Rooms > 20 {
			return fiber.NewError(422, "One of the limits is outside the allowed range.")
		}
		query, args = `UPDATE launch_program SET post_limit=$1,max_images=$2,videos_per_listing=$3,max_provider_videos=$4,video_seconds=$5,daily_videos=$6,town_hall_rooms=$7,updated_at=now()`, []any{in.Posts, in.Images, in.Videos, in.Live, in.Seconds, in.Daily, in.Rooms}
	default:
		return fiber.NewError(422, "Choose start, schedule_end, end_now or limits.")
	}
	return l.change(c, "free_launch_"+in.Action, "launch_program", query, args)
}

func (l *LaunchController) SetLoad(c *fiber.Ctx) error {
	var in struct {
		Capacity int   `json:"capacity_rps"`
		Slowdown *int  `json:"slowdown"`
		Queue    *bool `json:"queue_enabled"`
		Video    *int  `json:"monthly_video_minutes"`
	}
	if len(c.Body()) > 4096 || c.BodyParser(&in) != nil || in.Queue == nil || in.Video == nil {
		return fiber.ErrBadRequest
	}
	if in.Capacity < 10 || in.Capacity > 100000 || *in.Video < 0 || *in.Video > 100000000 || (in.Slowdown != nil && *in.Slowdown != 1 && *in.Slowdown != 2 && *in.Slowdown != 4) {
		return fiber.NewError(422, "One of the settings is outside the allowed range.")
	}
	return l.change(c, "service_load_changed", "service_load", `UPDATE service_load SET capacity_rps=$1,slowdown=$2,queue_enabled=$3,monthly_video_minutes=$4,queue_active=queue_active AND $3`, []any{in.Capacity, in.Slowdown, *in.Queue, *in.Video})
}

func (l *LaunchController) change(c *fiber.Ctx, action, table, query string, args []any) error {
	ctx := c.Context()
	tx, err := l.db.Begin(ctx)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return fiber.NewError(503, "The change could not be saved. Please retry.")
	}
	if tag.RowsAffected() == 0 {
		return fiber.NewError(409, "The free launch is not running, so it has no end date to set.")
	}
	if _, err = tx.Exec(ctx, fmt.Sprintf(`INSERT INTO admin_audit_logs(actor_id,action,entity_type,metadata) SELECT $1::uuid,$2,'%s',to_jsonb(t)-'singleton' FROM %s t`, table, table), c.Locals("admin_id"), action); err != nil {
		return fiber.NewError(503, "The change could not be saved. Please retry.")
	}
	if err = tx.Commit(ctx); err != nil {
		return fiber.NewError(503, "The change could not be confirmed. Reload before trying again.")
	}
	_ = traffic.Load(ctx, l.db)
	return l.Status(c)
}
