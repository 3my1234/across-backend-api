package controllers

import (
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
)

// Admin review of events people reported. Five reports hide an event automatically;
// the team restores it, removes it for good, or keeps it and closes the reports.

type adminEventReport struct {
	Reason    string    `json:"reason"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

type adminEvent struct {
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Description   string             `json:"description"`
	BusinessName  string             `json:"business_name"`
	StartsAt      time.Time          `json:"starts_at"`
	EndsAt        time.Time          `json:"ends_at"`
	Venue         string             `json:"venue"`
	City          string             `json:"city"`
	PosterURL     string             `json:"poster_url"`
	VideoURL      string             `json:"video_url"`
	State         string             `json:"state"`
	RemovedReason string             `json:"removed_reason"`
	OpenReports   int                `json:"open_reports"`
	Reports       []adminEventReport `json:"reports"`
}

// AdminReports lists events with open reports, plus events hidden by reports or
// removed by the team in the last 30 days (so a wrong decision can be undone).
func (e *EventController) AdminReports(c *fiber.Ctx) error {
	rows, err := e.db.Query(c.Context(), `
SELECT e.id::text,e.title,e.description,COALESCE(o.business_name,''),e.starts_at,e.ends_at,e.venue,e.city,e.poster_url,COALESCE(e.video_url,''),
 e.state,COALESCE(e.removed_reason,''),
 (SELECT count(*) FROM community_event_reports r WHERE r.event_id=e.id AND r.state='open')::int,
 COALESCE((SELECT jsonb_agg(jsonb_build_object('reason',r.reason,'state',r.state,'created_at',r.created_at) ORDER BY r.created_at DESC)
   FROM community_event_reports r WHERE r.event_id=e.id),'[]'::jsonb)
FROM community_events e JOIN provider_organizations o ON o.id=e.provider_id
WHERE EXISTS(SELECT 1 FROM community_event_reports r WHERE r.event_id=e.id AND r.state='open')
   OR (e.state='hidden' OR (e.state='removed' AND e.removed_reason='admin')) AND e.updated_at > now()-interval '30 days'
ORDER BY (e.state='hidden') DESC, e.updated_at DESC
LIMIT 100`)
	if err != nil {
		log.Printf("admin event reports: %v", err)
		return fiber.ErrServiceUnavailable
	}
	defer rows.Close()
	items := []adminEvent{}
	for rows.Next() {
		var item adminEvent
		var reports []byte
		if err = rows.Scan(&item.ID, &item.Title, &item.Description, &item.BusinessName, &item.StartsAt, &item.EndsAt, &item.Venue, &item.City,
			&item.PosterURL, &item.VideoURL, &item.State, &item.RemovedReason, &item.OpenReports, &reports); err != nil {
			log.Printf("admin event reports scan: %v", err)
			return fiber.ErrServiceUnavailable
		}
		if err = json.Unmarshal(reports, &item.Reports); err != nil {
			return fiber.ErrServiceUnavailable
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		return fiber.ErrServiceUnavailable
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(fiber.Map{"items": items})
}

// AdminDecide applies the team's decision: restore (show again), remove (take down
// for good) or keep (leave it showing and close the reports). Reports are closed in
// every case so the event is not hidden again by the same reports.
func (e *EventController) AdminDecide(c *fiber.Ctx) error {
	id, action := c.Params("id"), strings.TrimSpace(c.Params("action"))
	if uuid.Validate(id) != nil {
		return fiber.ErrBadRequest
	}
	var set, where string
	switch action {
	case "restore":
		set, where = `state='live',removed_reason=NULL`, `(state='hidden' OR (state='removed' AND removed_reason='admin'))`
	case "remove":
		set, where = `state='removed',removed_reason='admin'`, `state IN ('live','hidden')`
	case "keep":
		set, where = `state=state`, `state='live'`
	default:
		return fiber.ErrNotFound
	}
	ctx := c.Context()
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(ctx)
	result, err := tx.Exec(ctx, `UPDATE community_events SET `+set+` WHERE id=$1::uuid AND `+where, id)
	if err != nil {
		log.Printf("admin event %s: %v", action, err)
		return fiber.ErrServiceUnavailable
	}
	if result.RowsAffected() != 1 {
		return fiber.NewError(fiber.StatusConflict, "This event changed. Refresh and look again.")
	}
	if _, err = tx.Exec(ctx, `UPDATE community_event_reports SET state='resolved' WHERE event_id=$1::uuid AND state='open'`, id); err != nil {
		return fiber.ErrServiceUnavailable
	}
	actor, _ := c.Locals("admin_id").(string)
	if _, err = tx.Exec(ctx, `INSERT INTO admin_audit_logs(actor_id,action,entity_type,entity_id,metadata)
 VALUES(NULLIF($1,'')::uuid,$2,'community_event',$3::uuid,'{}'::jsonb)`, actor, "event_"+action, id); err != nil {
		log.Printf("admin event audit: %v", err)
		return fiber.ErrServiceUnavailable
	}
	if err = tx.Commit(ctx); err != nil {
		return fiber.ErrServiceUnavailable
	}
	return c.SendStatus(fiber.StatusNoContent)
}
