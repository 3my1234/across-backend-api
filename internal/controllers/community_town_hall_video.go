package controllers

import (
	"context"
	"errors"
	"log"
	"math"
	"regexp"
	"strings"
	"time"

	"across/backend/internal/config"
	"across/backend/internal/streamvideo"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Town Hall request videos. Any signed-in customer can add one video of up to 60
// seconds to a request. The phone uploads it straight to Cloudflare Stream through a
// one-time URL; this server only reserves, checks and attaches it. Videos of finished
// requests are deleted a week later, so storage is spent only on live requests.
const (
	hallVideoSeconds       = 60
	hallVideoMaxBytes      = 200 * 1024 * 1024
	hallVideoDailyLimit    = 6
	hallVideoPendingLimit  = 2
	hallVideoUnusedAge     = 24 * time.Hour
	hallVideoAfterRequest  = 7 * 24 * time.Hour
	hallVideoStatusSpacing = 3 * time.Second
)

// hallOpenRequestLimit is how many requests one person may have open at once.
var hallOpenRequestLimit = 3

// Town Hall text shows only the area: phone numbers belong in the private chat.
var hallPhonePattern = regexp.MustCompile(`(\+?234|0)[789][01]\d{8}`)

func hallTextHasPhone(text string) bool {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r == '+' {
			return r
		}
		if r == ' ' || r == '-' || r == '.' || r == '(' || r == ')' {
			return -1
		}
		return '|'
	}, text)
	return hallPhonePattern.MatchString(digits)
}

// HallVideoUpload reserves a one-time Stream upload for a Town Hall request video.
func (s *CommunityController) HallVideoUpload(c *fiber.Ctx) error {
	actor := communityActor(c)
	stream := s.market.stream
	if stream == nil {
		return fiber.NewError(404, "Videos for requests are not switched on yet. You can post your request with words.")
	}
	var payload struct {
		UploadLength int64 `json:"upload_length"`
	}
	if c.BodyParser(&payload) != nil {
		return fiber.ErrBadRequest
	}
	if payload.UploadLength <= 0 || payload.UploadLength > hallVideoMaxBytes {
		return fiber.NewError(422, "This video is too big. Record a shorter one, up to 1 minute.")
	}
	if err := s.reserveHallVideo(c.UserContext(), actor); err != nil {
		return err
	}
	usage, err := stream.StorageUsage(c.UserContext())
	if err != nil {
		c.Set("Retry-After", "30")
		return c.Status(503).JSON(fiber.Map{"message": "The video service is busy. Try again shortly, or post with words only."})
	}
	var reserve int
	_ = s.db.QueryRow(c.UserContext(), `SELECT stream_storage_reserve_minutes FROM provider_video_launch_policy WHERE singleton`).Scan(&reserve)
	if usage.LimitMinutes > 0 && usage.StoredMinutes+float64(reserve)+1 > usage.LimitMinutes {
		log.Printf("stream storage near limit (town hall): stored_minutes=%.0f limit_minutes=%.0f", usage.StoredMinutes, usage.LimitMinutes)
		c.Set("Retry-After", "600")
		return c.Status(503).JSON(fiber.Map{"message": "Video storage is full for now. Post your request with words, and add a video later."})
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Second)
	defer cancel()
	uploadURL, uid, err := stream.CreateUpload(ctx, payload.UploadLength, hallVideoSeconds, actor, "town hall "+actor, time.Now().Add(streamUploadWindow))
	if err != nil {
		c.Set("Retry-After", "15")
		return c.Status(503).JSON(fiber.Map{"message": "The video upload could not start. Please try again."})
	}
	stream.Forget()
	key := "hall/" + actor + "/" + uid
	if _, err = s.db.Exec(c.UserContext(), `INSERT INTO town_hall_video_uploads(key,user_id,stream_uid,size_bytes,expires_at) VALUES($1,$2::uuid,$3,$4,clock_timestamp()+$5::interval)`, key, actor, uid, payload.UploadLength, streamUploadWindow.String()); err != nil {
		_ = stream.Delete(context.Background(), uid)
		return fiber.ErrServiceUnavailable
	}
	c.Set("Cache-Control", "private, no-store")
	return c.Status(201).JSON(fiber.Map{"key": key, "upload_url": uploadURL, "max_duration_seconds": hallVideoSeconds})
}

func (s *CommunityController) reserveHallVideo(ctx context.Context, actor string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('hall-video:'||$1))`, actor); err != nil {
		return fiber.ErrServiceUnavailable
	}
	var daily, pending int
	if err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at>=clock_timestamp()-interval '24 hours'),count(*) FILTER (WHERE state='processing' AND expires_at>clock_timestamp()) FROM town_hall_video_uploads WHERE user_id=$1::uuid`, actor).Scan(&daily, &pending); err != nil {
		return fiber.ErrServiceUnavailable
	}
	if daily >= hallVideoDailyLimit {
		return fiber.NewError(429, "You have added the most videos allowed today. Post with words, or try again tomorrow.")
	}
	if pending >= hallVideoPendingLimit {
		return fiber.NewError(429, "Another video is still uploading. Wait for it to finish, then try again.")
	}
	return tx.Commit(ctx)
}

type hallVideo struct {
	State, URL, Thumbnail, Code string
	Room                        *string
}

// HallVideoStatus tells the phone whether its uploaded video is ready.
func (s *CommunityController) HallVideoStatus(c *fiber.Ctx) error {
	key := c.Query("key")
	video, err := s.refreshHallVideo(c.UserContext(), communityActor(c), key)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(404, "This video was not found. Please add it again.")
	}
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	out := fiber.Map{"key": key, "status": video.State}
	switch video.State {
	case "complete":
		out["url"], out["thumbnail_url"] = video.URL, video.Thumbnail
	case "failed":
		out["message"] = hallVideoFailure(video.Code)
	}
	c.Set("Cache-Control", "private, no-store")
	return c.JSON(out)
}

func hallVideoFailure(code string) string {
	switch code {
	case "stream_too_long":
		return "This video is longer than 1 minute. Cut it shorter and add it again."
	case "stream_missing":
		return "The upload did not finish in time. Please add the video again."
	}
	return "This video could not be used. Try another recording."
}

// refreshHallVideo asks Cloudflare about an unfinished upload (at most every few
// seconds) and records it as ready once Stream has encoded it within 60 seconds.
func (s *CommunityController) refreshHallVideo(ctx context.Context, actor, key string) (hallVideo, error) {
	var v hallVideo
	var uid string
	var checked *time.Time
	var created time.Time
	err := s.db.QueryRow(ctx, `SELECT state,url,thumbnail_url,COALESCE(error_code,''),room_id::text,stream_uid,checked_at,created_at FROM town_hall_video_uploads WHERE key=$1 AND user_id=$2::uuid AND deleted_at IS NULL`, key, actor).Scan(&v.State, &v.URL, &v.Thumbnail, &v.Code, &v.Room, &uid, &checked, &created)
	if err != nil || v.State != "processing" || s.market.stream == nil || (checked != nil && time.Since(*checked) < hallVideoStatusSpacing) {
		return v, err
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream := s.market.stream
	info, err := stream.Video(call, uid)
	fail := func(code string, remove bool) (hallVideo, error) {
		if remove && stream.Delete(call, uid) == nil {
			stream.Forget()
			_, _ = s.db.Exec(ctx, `UPDATE town_hall_video_uploads SET deleted_at=clock_timestamp() WHERE key=$1`, key)
		}
		_, err := s.db.Exec(ctx, `UPDATE town_hall_video_uploads SET state='failed',error_code=$2,checked_at=clock_timestamp() WHERE key=$1 AND state='processing'`, key, code)
		return hallVideo{State: "failed", Code: code}, err
	}
	if errors.Is(err, streamvideo.ErrNotFound) {
		if time.Since(created) > streamUploadWindow {
			return fail("stream_missing", false)
		}
		_, err = s.db.Exec(ctx, `UPDATE town_hall_video_uploads SET checked_at=clock_timestamp() WHERE key=$1`, key)
		return v, err
	}
	if err != nil {
		return v, nil // a passing fault: the phone asks again
	}
	if info.State == "error" {
		code := "stream_error"
		if strings.Contains(strings.ToLower(info.ErrorReason), "duration") {
			code = "stream_too_long"
		}
		return fail(code, true)
	}
	if !info.Ready || info.Duration <= 0 || !strings.HasPrefix(info.HLS, "https://") {
		_, err = s.db.Exec(ctx, `UPDATE town_hall_video_uploads SET checked_at=clock_timestamp() WHERE key=$1`, key)
		return v, err
	}
	if info.Duration > hallVideoSeconds+1 {
		return fail("stream_too_long", true)
	}
	_, err = s.db.Exec(ctx, `UPDATE town_hall_video_uploads SET state='complete',url=$2,thumbnail_url=$3,duration_seconds=$4,size_bytes=$5,checked_at=clock_timestamp(),error_code=NULL WHERE key=$1 AND state='processing'`, key, info.HLS, info.Thumbnail, math.Min(info.Duration, hallVideoSeconds), max(info.Size, 1))
	return hallVideo{State: "complete", URL: info.HLS, Thumbnail: info.Thumbnail, Room: v.Room}, err
}

// attachHallVideo links a ready video to a new request inside its transaction.
func attachHallVideo(ctx context.Context, tx pgx.Tx, actor, key, room string) error {
	var url, thumb string
	err := tx.QueryRow(ctx, `UPDATE town_hall_video_uploads SET room_id=$3::uuid WHERE key=$1 AND user_id=$2::uuid AND state='complete' AND room_id IS NULL AND deleted_at IS NULL RETURNING url,thumbnail_url`, key, actor, room).Scan(&url, &thumb)
	if errors.Is(err, pgx.ErrNoRows) {
		return fiber.NewError(422, "Your video is not ready yet, or it was already used. Wait a moment, or add it again.")
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE town_hall_requests SET video_url=$2,video_thumbnail_url=$3 WHERE room_id=$1::uuid`, room, url, thumb)
	return err
}

// hallOpenRequestsFull reports whether the person already has the most open requests.
func hallOpenRequestsFull(ctx context.Context, tx pgx.Tx, actor, except string) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('hall-open:'||$1))`, actor); err != nil {
		return false, err
	}
	var open int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM chat_rooms r JOIN town_hall_requests h ON h.room_id=r.id WHERE r.kind='town_hall' AND r.owner_user_id=$1::uuid AND r.state='open' AND h.engagement_deadline>clock_timestamp() AND r.id<>$2::uuid`, actor, except).Scan(&open)
	return open >= hallOpenRequestLimit, err
}

// RunTownHallVideoCleanup deletes request videos that were never used, never finished
// uploading, or belong to requests that ended over a week ago. Runs in the media worker.
func RunTownHallVideoCleanup(ctx context.Context, db *pgxpool.Pool, cfg config.Config, client *streamvideo.Client) (int, error) {
	if client == nil {
		client = newStreamClient(cfg)
	}
	if client == nil {
		return 0, nil
	}
	rows, err := db.Query(ctx, `SELECT v.key,v.stream_uid,v.room_id::text FROM town_hall_video_uploads v
		LEFT JOIN chat_rooms r ON r.id=v.room_id LEFT JOIN town_hall_requests h ON h.room_id=v.room_id
		WHERE v.deleted_at IS NULL AND (
		 (v.state<>'complete' AND v.expires_at<clock_timestamp()-interval '1 hour')
		 OR (v.state='complete' AND v.room_id IS NULL AND v.created_at<clock_timestamp()-$1::interval)
		 OR (v.room_id IS NOT NULL AND (r.id IS NULL OR h.room_id IS NULL OR (r.state<>'open' AND COALESCE(r.closed_at,r.last_message_at)<clock_timestamp()-$2::interval) OR h.engagement_deadline<clock_timestamp()-$2::interval)))
		ORDER BY v.created_at LIMIT 50`, hallVideoUnusedAge.String(), hallVideoAfterRequest.String())
	if err != nil {
		return 0, err
	}
	type target struct {
		key, uid string
		room     *string
	}
	var targets []target
	for rows.Next() {
		var t target
		if rows.Scan(&t.key, &t.uid, &t.room) == nil {
			targets = append(targets, t)
		}
	}
	rows.Close()
	deleted := 0
	for _, t := range targets {
		call, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := client.Delete(call, t.uid)
		cancel()
		if err != nil && !errors.Is(err, streamvideo.ErrNotFound) {
			continue
		}
		if _, err = db.Exec(ctx, `UPDATE town_hall_video_uploads SET deleted_at=clock_timestamp(),state=CASE WHEN state='complete' THEN state ELSE 'failed' END WHERE key=$1`, t.key); err == nil {
			if t.room != nil {
				_, _ = db.Exec(ctx, `UPDATE town_hall_requests SET video_url='',video_thumbnail_url='' WHERE room_id=$1::uuid`, *t.room)
			}
			deleted++
		}
	}
	if deleted > 0 {
		client.Forget()
	}
	return deleted, nil
}

