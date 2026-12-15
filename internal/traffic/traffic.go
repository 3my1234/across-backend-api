// Package traffic answers two questions for every API server: "how busy is ATL right
// now?" and "is the free launch on?". Servers count their own requests and signed-in
// people in memory, add them up in Redis, and one of them writes the total to the
// service_load row every half minute. Everything reads a small in-memory copy, so no
// customer request waits for it, and every failure leaves ATL open as normal.
package traffic

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"across/backend/internal/services"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	tick         = 10 * time.Second
	measureEvery = 25 * time.Second
	// A reading older than this is ignored: no waiting list and no slowdown.
	staleAfter = 3 * time.Minute
	// People seen in the last five minutes count as online. This is longer than the
	// slowest background check, so slowing phones down does not make them "leave".
	onlineMinutes = 5
	maxSeen       = 200000
	alertEmail    = "admin@atlxpres.com"
)

// Launch is the free launch every approved business gets while it is on.
type Launch struct {
	Active            bool       `json:"active"`
	EndsAt            *time.Time `json:"ends_at"`
	PostLimit         int        `json:"post_limit"`
	MaxImages         int        `json:"max_images"`
	VideosPerListing  int        `json:"videos_per_listing"`
	MaxProviderVideos int        `json:"max_provider_videos"`
	VideoSeconds      int        `json:"video_seconds"`
	DailyVideos       int        `json:"daily_videos"`
}

// CheckoutPaused: nobody is asked to pay while the launch is on, except in its last
// week, so a business can choose a plan before the free time ends.
func (l Launch) CheckoutPaused(now time.Time) bool {
	return l.Active && (l.EndsAt == nil || l.EndsAt.After(now.Add(7*24*time.Hour)))
}

type Snapshot struct {
	Launch       Launch
	Slowdown     int
	QueueActive  bool
	VideoMode    string // auto, tap (no autoplay) or off (cover pictures only)
	measuredAt   time.Time
	manualSlower *int
	autoSlower   int
	queueOn      bool
}

var (
	current  atomic.Pointer[Snapshot]
	requests atomic.Int64
	seenMu   sync.Mutex
	seen     = map[string]struct{}{}
)

// Now returns the latest known state; before the first load everything is normal.
func Now() Snapshot {
	s := Snapshot{Slowdown: 1, VideoMode: "auto"}
	if p := current.Load(); p != nil {
		s = *p
		if time.Since(p.measuredAt) > staleAfter {
			s.QueueActive, s.Slowdown = false, 1
			if p.manualSlower != nil {
				s.Slowdown = *p.manualSlower
			}
		}
		// The end date passes on time even if the database cannot be reached.
		if s.Launch.Active && s.Launch.EndsAt != nil && !s.Launch.EndsAt.After(time.Now()) {
			s.Launch = Launch{}
		}
	}
	return s
}

// Set replaces the in-memory state. For tests.
func Set(s Snapshot) {
	s.measuredAt = time.Now()
	current.Store(&s)
}

// CountRequests counts customer traffic; health checks are not customers.
func CountRequests(c *fiber.Ctx) error {
	if path := c.Path(); !strings.HasSuffix(path, "/health") && !strings.HasSuffix(path, "/ready") {
		requests.Add(1)
	}
	return c.Next()
}

// Seen marks a signed-in person as online.
func Seen(userID string) {
	seenMu.Lock()
	if len(seen) < maxSeen {
		// Fiber reuses request buffers, so keep our own copy.
		seen[strings.Clone(userID)] = struct{}{}
	}
	seenMu.Unlock()
}

// Run keeps the reading current until ctx ends. Safe on every API server at once.
func Run(ctx context.Context, db *pgxpool.Pool, cache *redis.Client) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	failed := false
	for {
		step, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := flush(step, cache, time.Now())
		if err == nil && cache != nil {
			err = Measure(step, db, cache, time.Now())
		}
		// The launch switch must be read even when Redis is down.
		if e := Load(step, db); err == nil {
			err = e
		}
		cancel()
		if err != nil && !failed && ctx.Err() == nil {
			log.Printf("traffic reading unavailable, ATL stays open as normal: %v", err)
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func requestKey(t time.Time) string { return fmt.Sprintf("traffic:requests:%d", t.Unix()/60) }
func onlineKey(t time.Time) string  { return fmt.Sprintf("traffic:online:%d", t.Unix()/60) }

func flush(ctx context.Context, cache *redis.Client, now time.Time) error {
	count := requests.Swap(0)
	seenMu.Lock()
	people := make([]any, 0, len(seen))
	for id := range seen {
		people = append(people, id)
	}
	clear(seen)
	seenMu.Unlock()
	if cache == nil || (count == 0 && len(people) == 0) {
		return nil
	}
	pipe := cache.Pipeline()
	pipe.IncrBy(ctx, requestKey(now), count)
	pipe.Expire(ctx, requestKey(now), 10*time.Minute)
	for start := 0; start < len(people); start += 1000 {
		pipe.PFAdd(ctx, onlineKey(now), people[start:min(start+1000, len(people))]...)
	}
	if len(people) > 0 {
		pipe.Expire(ctx, onlineKey(now), 10*time.Minute)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// nextSlowdown speeds protection up at once and relaxes it slowly: slower phones send
// fewer requests, so relaxing on the first quiet reading would bounce up and down.
func nextSlowdown(percent float64, now int, since time.Duration) int {
	target := 1
	if percent >= 80 {
		target = 4
	} else if percent >= 60 {
		target = 2
	}
	if target > now {
		return target
	}
	if since >= 10*time.Minute {
		if now == 4 && percent < 50 {
			return 2
		}
		if now == 2 && percent < 35 {
			return 1
		}
	}
	return now
}

// The waiting list opens when ATL is full and closes once there is real room again.
func nextQueue(percent float64, enabled, active bool) bool {
	return enabled && (percent >= 100 || (active && percent >= 85))
}

// Measure adds up all servers. Whichever server gets the row does the work.
func Measure(ctx context.Context, db *pgxpool.Pool, cache *redis.Client, now time.Time) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var capacity, slow, videoLimit int
	var changed time.Time
	var enabled, active, checkVideo bool
	var video float64
	err = tx.QueryRow(ctx, `SELECT capacity_rps,auto_slowdown,slowdown_changed_at,queue_enabled,queue_active,monthly_video_minutes,video_minutes::float8,
 video_checked_at IS NULL OR video_checked_at<$1::timestamptz-interval '5 minutes' OR date_trunc('month',video_checked_at)<>date_trunc('month',$1::timestamptz)
 FROM service_load WHERE measured_at IS NULL OR measured_at<=$1::timestamptz-$2::interval FOR UPDATE SKIP LOCKED`, now, measureEvery.String()).
		Scan(&capacity, &slow, &changed, &enabled, &active, &videoLimit, &video, &checkVideo)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	// The last two complete minutes, so one short burst does not trigger anything.
	var total int64
	for _, back := range []time.Duration{time.Minute, 2 * time.Minute} {
		n, e := cache.Get(ctx, requestKey(now.Add(-back))).Int64()
		if e != nil && e != redis.Nil {
			return e
		}
		total += n
	}
	keys := make([]string, 0, onlineMinutes+1)
	for i := 0; i <= onlineMinutes; i++ {
		keys = append(keys, onlineKey(now.Add(-time.Duration(i)*time.Minute)))
	}
	online, err := cache.PFCount(ctx, keys...).Result()
	if err != nil {
		return err
	}
	rps := float64(total) / 120
	percent := rps / float64(capacity) * 100
	next := nextSlowdown(percent, slow, now.Sub(changed))
	if checkVideo {
		if err = tx.QueryRow(ctx, `SELECT COALESCE(sum(watched_ms),0)::float8/60000 FROM discovery_video_watch WHERE day>=date_trunc('month',$1::timestamptz)::date`, now).Scan(&video); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE service_load SET online_people=$1,requests_per_second=round($2::numeric,2),auto_slowdown=$3,
 slowdown_changed_at=CASE WHEN auto_slowdown<>$3 THEN $4::timestamptz ELSE slowdown_changed_at END,queue_active=$5,video_minutes=$6,
 video_checked_at=CASE WHEN $7 THEN $4::timestamptz ELSE video_checked_at END,measured_at=$4::timestamptz`,
		online, rps, next, now, nextQueue(percent, enabled, active), video, checkVideo); err != nil {
		return err
	}
	if err = alertOwner(ctx, tx, now, percent, rps, online, video, videoLimit); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// One email a day for each level of busy, and one a month for each video level.
func alertOwner(ctx context.Context, tx pgx.Tx, now time.Time, percent, rps float64, online int64, video float64, videoLimit int) error {
	level, what := 0, ""
	switch {
	case percent >= 100:
		level, what = 100, "ATL is full. If the waiting list is on, new people are being asked to wait. People who already have an account carry on as normal."
	case percent >= 80:
		level, what = 80, "ATL is very busy. Phones are now checking for updates less often to keep the app fast."
	case percent >= 60:
		level, what = 60, "ATL is getting busy. Nothing is wrong, but it is time to plan more room."
	}
	if level > 0 {
		message := fmt.Sprintf("%s\n\nRight now: about %d people online, %.0f%% of what we tested.", what, online, percent)
		if err := queueAlert(ctx, tx, fmt.Sprintf("traffic:%d:%s", level, now.UTC().Format("2006-01-02")), fmt.Sprintf("ATL is %d%% full", level), message); err != nil {
			return err
		}
	}
	if videoLimit > 0 {
		used := video / float64(videoLimit) * 100
		level, what = 0, ""
		if used >= 100 {
			level, what = 100, "The monthly video limit is reached. The app now shows cover pictures instead of videos until next month, or until you raise the limit."
		} else if used >= 80 {
			level, what = 80, "Videos have used most of this month's limit. They no longer play by themselves; people tap to watch."
		}
		if level > 0 {
			message := fmt.Sprintf("%s\n\nUsed so far: about %.0f of %d minutes.", what, video, videoLimit)
			return queueAlert(ctx, tx, fmt.Sprintf("video-budget:%d:%s", level, now.UTC().Format("2006-01")), fmt.Sprintf("ATL videos: %d%% of this month's limit", level), message)
		}
	}
	return nil
}

func queueAlert(ctx context.Context, tx pgx.Tx, key, subject, message string) error {
	err := services.QueueDirectMarketplaceEmail(ctx, tx, alertEmail, "ATL Xpres", key, map[string]string{"subject": subject, "title": subject, "message": message})
	if err == services.ErrRecipientSuppressed {
		return nil
	}
	return err
}

func videoMode(minutes float64, limit int) string {
	switch {
	case minutes >= float64(limit):
		return "off"
	case minutes >= float64(limit)*0.8:
		return "tap"
	}
	return "auto"
}

// Load refreshes this server's copy. Call it after an admin change so that server
// answers with the new setting at once; the others follow within ten seconds.
func Load(ctx context.Context, db *pgxpool.Pool) error {
	s := Snapshot{}
	var measured *time.Time
	var active bool
	var video float64
	var videoLimit int
	l := &s.Launch
	err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM active_launch),p.ends_at,p.post_limit,p.max_images,p.videos_per_listing,p.max_provider_videos,p.video_seconds,p.daily_videos,
 s.slowdown,s.auto_slowdown,s.queue_enabled,s.queue_active,s.video_minutes::float8,s.monthly_video_minutes,s.measured_at
 FROM launch_program p CROSS JOIN service_load s`).Scan(&active, &l.EndsAt, &l.PostLimit, &l.MaxImages, &l.VideosPerListing, &l.MaxProviderVideos, &l.VideoSeconds, &l.DailyVideos,
		&s.manualSlower, &s.autoSlower, &s.queueOn, &s.QueueActive, &video, &videoLimit, &measured)
	if err != nil {
		return err
	}
	if active {
		l.Active = true
	} else {
		s.Launch = Launch{}
	}
	s.Slowdown = s.autoSlower
	if s.manualSlower != nil {
		s.Slowdown = *s.manualSlower
	}
	s.QueueActive = s.QueueActive && s.queueOn
	s.VideoMode = videoMode(video, videoLimit)
	if measured != nil {
		s.measuredAt = *measured
	}
	current.Store(&s)
	return nil
}
