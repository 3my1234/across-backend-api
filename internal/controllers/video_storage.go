package controllers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"across/backend/internal/config"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// videoInUse is true while any product or service of the business (archived and draft
// ones included) or any of its events (not removed) uses the video u.url.
const videoInUse = `(EXISTS(SELECT 1 FROM products p WHERE p.provider_id=u.provider_id AND COALESCE(to_jsonb(p)#>'{factory_details,video_urls}','[]'::jsonb) @> jsonb_build_array(u.url))
 OR EXISTS(SELECT 1 FROM provider_listings l WHERE l.provider_id=u.provider_id AND COALESCE(to_jsonb(l)#>'{attributes,video_urls}','[]'::jsonb) @> jsonb_build_array(u.url))
 OR EXISTS(SELECT 1 FROM community_events e WHERE e.provider_id=u.provider_id AND e.video_url=u.url AND e.state<>'removed'))`

// unusedVideoDue is true for a finished video that has been unused for the set number of
// days, and only while a super admin has turned deletion on. Needs pol and u.
const unusedVideoDue = `pol.unused_video_delete AND u.state='complete' AND u.unused_since<clock_timestamp()-make_interval(days=>pol.unused_video_days)`

// RunUnusedVideoMark records when each finished video stopped being used, and clears
// the mark when a listing uses it again. Runs in the media worker every few minutes.
func RunUnusedVideoMark(ctx context.Context, db *pgxpool.Pool) error {
	if _, err := db.Exec(ctx, `UPDATE provider_video_uploads u SET unused_since=clock_timestamp() WHERE u.state='complete' AND u.stream_deleted_at IS NULL AND u.unused_since IS NULL AND u.url IS NOT NULL AND NOT `+videoInUse); err != nil {
		return err
	}
	_, err := db.Exec(ctx, `UPDATE provider_video_uploads u SET unused_since=NULL WHERE u.unused_since IS NOT NULL AND `+videoInUse)
	return err
}

// r2VideoPrefix is the public folder of one finished R2 video.
func r2VideoPrefix(key string) (string, bool) {
	parts := strings.Split(strings.TrimPrefix(key, r2KeyPrefix), "/")
	if !strings.HasPrefix(key, r2KeyPrefix) || len(parts) != 2 || uuid.Validate(parts[0]) != nil || uuid.Validate(parts[1]) != nil {
		return "", false
	}
	return r2VideoFolder + parts[0] + "/" + parts[1] + "/", true
}

// RunR2VideoCleanup removes R2 uploads that never arrived or failed (the original and
// any half-published sizes), and, only when deletion is turned on, finished videos that
// have been unused for the set number of days.
func RunR2VideoCleanup(ctx context.Context, db *pgxpool.Pool, cfg config.Config, client *http.Client) (int, error) {
	upload, video := r2Clients(cfg)
	if upload == nil {
		return 0, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	rows, err := db.Query(ctx, `SELECT u.key,u.state,COALESCE(u.url,'') FROM provider_video_uploads u CROSS JOIN provider_video_launch_policy pol
		WHERE pol.singleton AND u.key LIKE 'r2/%' AND u.stream_deleted_at IS NULL AND (
		 (u.state IN('pending','failed') AND u.expires_at<clock_timestamp()-interval '1 hour')
		 OR (`+unusedVideoDue+`))
		ORDER BY u.created_at LIMIT 20`)
	if err != nil {
		return 0, err
	}
	type target struct{ key, state, url string }
	var targets []target
	for rows.Next() {
		var t target
		if rows.Scan(&t.key, &t.state, &t.url) == nil {
			targets = append(targets, t)
		}
	}
	rows.Close()
	released := 0
	for _, t := range targets {
		prefix, ok := r2VideoPrefix(t.key)
		if !ok {
			continue
		}
		call, cancel := context.WithTimeout(ctx, time.Minute)
		err := video.DeletePrefix(call, client, prefix)
		if err == nil {
			if target, e := upload.ObjectDeleteURL(t.key, time.Minute); e == nil {
				request, _ := http.NewRequestWithContext(call, http.MethodDelete, target, nil)
				if response, e := client.Do(request); e == nil {
					response.Body.Close()
				} else {
					err = e
				}
			}
		}
		cancel()
		if err != nil {
			continue
		}
		if _, err = db.Exec(ctx, `UPDATE provider_video_uploads SET stream_deleted_at=clock_timestamp(),state=CASE WHEN state='complete' THEN state ELSE 'failed' END,error_code=CASE WHEN state='complete' THEN error_code ELSE COALESCE(error_code,'stream_missing') END WHERE key=$1`, t.key); err == nil {
			if t.url != "" {
				_, _ = db.Exec(ctx, `DELETE FROM provider_post_video_assets WHERE url=$1`, t.url)
			}
			released++
		}
	}
	return released, nil
}

// VideoStorageController is the super admin's page for where videos are kept.
type VideoStorageController struct {
	db  *pgxpool.Pool
	cfg config.Config
}

func NewVideoStorageController(db *pgxpool.Pool, cfg config.Config) *VideoStorageController {
	return &VideoStorageController{db: db, cfg: cfg}
}

// Status shows the switch, the trial accounts, the cleanup setting and today's counts.
func (v *VideoStorageController) Status(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.UserContext(), 5*time.Second)
	defer cancel()
	var raw []byte
	err := v.db.QueryRow(ctx, `SELECT jsonb_build_object(
 'video_backend',p.video_backend,'unused_video_days',p.unused_video_days,'unused_video_delete',p.unused_video_delete,
 'trial',COALESCE((SELECT jsonb_agg(jsonb_build_object('email',u.email,'name',COALESCE(NULLIF(trim(u.full_name),''),u.email)) ORDER BY u.email) FROM users u WHERE u.id=ANY(p.r2_trial_user_ids)),'[]'::jsonb),
 'videos',(SELECT jsonb_build_object(
   'stream',count(*) FILTER (WHERE processing_mode='stream'),
   'r2',count(*) FILTER (WHERE key LIKE 'r2/%'),
   'unused',count(*) FILTER (WHERE unused_since IS NOT NULL),
   'unused_due',count(*) FILTER (WHERE unused_since<clock_timestamp()-make_interval(days=>p.unused_video_days)))
  FROM provider_video_uploads WHERE state='complete' AND stream_deleted_at IS NULL))
 FROM provider_video_launch_policy p WHERE p.singleton`).Scan(&raw)
	if err != nil {
		return fiber.NewError(503, "The video settings could not be loaded. Please retry.")
	}
	c.Set("Cache-Control", "private, no-store")
	// r2_ready says whether the R2 keys are in place on the server; the switch needs them.
	return c.Type("json").Send([]byte(fmt.Sprintf(`{"r2_ready":%t,%s`, v.cfg.R2Configured(), strings.TrimPrefix(string(raw), "{"))))
}

// Set changes the switch, the trial accounts and the cleanup setting. Every change is
// written to the audit log.
func (v *VideoStorageController) Set(c *fiber.Ctx) error {
	var in struct {
		Backend string   `json:"video_backend"`
		Trial   []string `json:"trial_emails"`
		Days    int      `json:"unused_video_days"`
		Delete  bool     `json:"unused_video_delete"`
		Confirm string   `json:"confirm"`
	}
	if len(c.Body()) > 8192 || c.BodyParser(&in) != nil {
		return fiber.ErrBadRequest
	}
	if in.Backend != "stream" && in.Backend != "r2" {
		return fiber.NewError(422, "Choose stream or r2.")
	}
	if in.Days < 7 || in.Days > 365 {
		return fiber.NewError(422, "Choose between 7 and 365 days.")
	}
	if len(in.Trial) > 50 {
		return fiber.NewError(422, "At most 50 trial accounts.")
	}
	if (in.Backend == "r2" || len(in.Trial) > 0) && !v.cfg.R2Configured() {
		return fiber.NewError(422, "R2 is not set up on the server yet. Add the R2 keys first; videos stay on Stream.")
	}
	emails := make([]string, 0, len(in.Trial))
	seen := map[string]bool{}
	for _, raw := range in.Trial {
		email := strings.ToLower(strings.TrimSpace(raw))
		if email != "" && !seen[email] {
			seen[email] = true
			emails = append(emails, email)
		}
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 5*time.Second)
	defer cancel()
	tx, err := v.db.Begin(ctx)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(ctx)
	var wasDeleting bool
	if err = tx.QueryRow(ctx, `SELECT unused_video_delete FROM provider_video_launch_policy WHERE singleton FOR UPDATE`).Scan(&wasDeleting); err != nil {
		return fiber.ErrServiceUnavailable
	}
	if in.Delete && !wasDeleting && in.Confirm != "DELETE UNUSED" {
		return fiber.NewError(422, "Look at the unused videos list first, then type DELETE UNUSED to let ATL delete videos unused for that many days.")
	}
	var missing []string
	if err = tx.QueryRow(ctx, `SELECT COALESCE(array_agg(e ORDER BY e) FILTER (WHERE u.id IS NULL),'{}') FROM unnest($1::text[]) e LEFT JOIN users u ON lower(u.email)=e`, emails).Scan(&missing); err != nil {
		return fiber.ErrServiceUnavailable
	}
	if len(missing) > 0 {
		return fiber.NewError(422, "No ATL account uses: "+strings.Join(missing, ", "))
	}
	if _, err = tx.Exec(ctx, `UPDATE provider_video_launch_policy SET video_backend=$1,unused_video_days=$2,unused_video_delete=$3,
		r2_trial_user_ids=COALESCE((SELECT array_agg(DISTINCT u.id) FROM users u WHERE lower(u.email)=ANY($4::text[])),'{}') WHERE singleton`, in.Backend, in.Days, in.Delete, emails); err != nil {
		return fiber.NewError(503, "The change could not be saved. Please retry.")
	}
	if _, err = tx.Exec(ctx, `INSERT INTO admin_audit_logs(actor_id,action,entity_type,metadata) VALUES($1::uuid,'video_storage_changed','provider_video_launch_policy',jsonb_build_object('video_backend',$2::text,'trial_emails',$3::text[],'unused_video_days',$4::int,'unused_video_delete',$5::boolean))`, c.Locals("admin_id"), in.Backend, emails, in.Days, in.Delete); err != nil {
		return fiber.NewError(503, "The change could not be saved. Please retry.")
	}
	if err = tx.Commit(ctx); err != nil {
		return fiber.NewError(503, "The change could not be confirmed. Reload before trying again.")
	}
	return v.Status(c)
}

// Unused lists finished videos that no listing has used for the set number of days
// (and the newer ones on their way there), so a person can look before anything is deleted.
func (v *VideoStorageController) Unused(c *fiber.Ctx) error {
	ctx, cancel := context.WithTimeout(c.UserContext(), 8*time.Second)
	defer cancel()
	rows, err := v.db.Query(ctx, `SELECT u.key,o.business_name,u.created_at,u.unused_since,COALESCE(u.url,''),COALESCE(u.thumbnail_url,''),u.size_bytes,COALESCE(u.duration_seconds,0),
		CASE WHEN u.processing_mode='stream' THEN 'stream' WHEN u.key LIKE 'r2/%' THEN 'r2' ELSE 'old' END,
		u.unused_since<clock_timestamp()-make_interval(days=>p.unused_video_days)
		FROM provider_video_uploads u JOIN provider_organizations o ON o.id=u.provider_id CROSS JOIN provider_video_launch_policy p
		WHERE p.singleton AND u.state='complete' AND u.stream_deleted_at IS NULL AND u.unused_since IS NOT NULL
		ORDER BY u.unused_since LIMIT 300`)
	if err != nil {
		return fiber.NewError(503, "The unused videos could not be loaded. Please retry.")
	}
	defer rows.Close()
	type item struct {
		Key       string    `json:"key"`
		Business  string    `json:"business"`
		Created   time.Time `json:"created_at"`
		Since     time.Time `json:"unused_since"`
		URL       string    `json:"url"`
		Thumbnail string    `json:"thumbnail_url"`
		Size      int64     `json:"size_bytes"`
		Seconds   float64   `json:"duration_seconds"`
		Storage   string    `json:"storage"`
		Due       bool      `json:"due"`
	}
	items := []item{}
	for rows.Next() {
		var it item
		if err = rows.Scan(&it.Key, &it.Business, &it.Created, &it.Since, &it.URL, &it.Thumbnail, &it.Size, &it.Seconds, &it.Storage, &it.Due); err != nil {
			return fiber.NewError(503, "The unused videos could not be loaded. Please retry.")
		}
		items = append(items, it)
	}
	if rows.Err() != nil {
		return fiber.NewError(503, "The unused videos could not be loaded. Please retry.")
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(fiber.Map{"videos": items})
}
