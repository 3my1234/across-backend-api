package controllers

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gofiber/fiber/v2"
)

type providerPostPolicy struct {
	JobLimit           int    `json:"active_job_limit,omitempty"`
	ActiveJobs         int    `json:"active_jobs_used,omitempty"`
	Rooms              int    `json:"town_hall_room_limit"`
	Weight             int    `json:"promotional_weight"`
	DirectMessaging    bool   `json:"direct_messaging"`
	Recommended        bool   `json:"recommended"`
	Search             bool   `json:"town_hall_search"`
	Posts              int    `json:"post_limit"`
	Images             int    `json:"max_images"`
	Videos             int    `json:"max_videos"`
	VideoSeconds       int    `json:"max_video_seconds"`
	ProviderVideos     int    `json:"max_provider_videos,omitempty"`
	VideoBytes         int64  `json:"max_video_bytes,omitempty"`
	VideoUploadsPaused bool   `json:"video_uploads_paused,omitempty"`
	TownHall           bool   `json:"town_hall"`
	Visibility         string `json:"visibility"`
	Combined           bool   `json:"combined_limit"`
	DailyVideos        int    `json:"daily_video_uploads,omitempty"`
	FreeLaunch         bool   `json:"free_launch,omitempty"`
}

func postPolicy(tier string) providerPostPolicy {
	p := providerPostPolicy{Posts: 1, Images: 1, Weight: 1, VideoSeconds: 60, Visibility: "limited", Combined: true, DirectMessaging: true, Recommended: true}
	switch tier {
	case "bronze":
		p.Posts = 3
		p.Images = 3
		p.Rooms = 3
		p.Weight = 1
		p.Visibility = "basic"
	case "silver":
		p.Posts = 10
		p.Images = 5
		p.Rooms = 5
		p.Weight = 2
		p.Visibility = "standard"
	case "gold":
		p.Posts = 25
		p.Images = 8
		p.Rooms = 8
		p.Weight = 3
		p.Videos = 2
		p.Visibility = "enhanced"
	case "diamond":
		p.Posts = 60
		p.Images = 12
		p.Rooms = 10
		p.Weight = 5
		p.Videos = 5
		p.Visibility = "premium"
	}
	p.TownHall = p.Rooms > 0
	p.Search = p.TownHall
	return p
}
func (m *ProviderMarketplaceController) postPolicy(ctx context.Context, id string) (providerPostPolicy, error) {
	var raw []byte
	err := m.db.QueryRow(ctx, `SELECT provider_current_benefits($1::uuid)`, id).Scan(&raw)
	var policy providerPostPolicy
	if err == nil {
		err = json.Unmarshal(raw, &policy)
	}
	return policy, err
}
func (m *ProviderMarketplaceController) ProviderPostPolicy(c *fiber.Ctx) error {
	c.Set("Cache-Control", "private, no-store")
	u, _ := c.Locals("user_id").(string)
	p, _, err := m.providerForUser(c.Context(), u)
	if err != nil {
		return fiber.ErrForbidden
	}
	policy, err := m.postPolicy(c.Context(), p)
	if err != nil {
		return fiber.NewError(503, "Your plan limits could not be loaded. Please retry.")
	}
	usage, err := m.providerEntitlements(c.Context(), p)
	if err != nil {
		return fiber.NewError(503, "Your plan usage could not be loaded. Please retry.")
	}
	stream := m.streamRequested(c)
	if !stream {
		// Older app builds upload through S3/FFmpeg, which keeps its 180s / 50 MiB limits.
		policy.VideoSeconds = min(policy.VideoSeconds, maxPostVideoSeconds)
		if policy.VideoBytes == 0 || policy.VideoBytes > maxPostVideoBytes {
			policy.VideoBytes = maxPostVideoBytes
		}
	}
	raw, _ := json.Marshal(policy)
	var result fiber.Map
	_ = json.Unmarshal(raw, &result)
	result["video_upload_mode"] = map[bool]string{true: "stream", false: "storage"}[stream]
	result["usage"] = usage
	result["entitlements_version"] = 1
	// The phone checks the daily video allowance before it spends time shrinking a video.
	if used, next, err := videoDailyUsage(c.Context(), m.db, p); err == nil {
		result["daily_videos_used"] = used
		if policy.DailyVideos > 0 && used >= policy.DailyVideos && !next.IsZero() {
			result["next_video_at"] = next.UTC().Format(time.RFC3339)
			result["next_video_message"] = videoDailyLimitMessage(policy.DailyVideos, next)
		}
	}
	return c.JSON(result)
}

func mustJSONVideos(v []string) string {
	if v == nil {
		v = []string{}
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// Custom legacy plans keep their configured combined allowance.
func planPostPolicy(code string, limit int) providerPostPolicy {
	p := postPolicy(providerPlanTier(code))
	if providerPlanTier(code) == "" && limit > 0 {
		p.Posts = limit
	}
	return p
}

// Database policy overrides only current upload benefits; legacy custom post limits remain.
func mergedPlanPolicy(code string, limit int, raw []byte) providerPostPolicy {
	p := planPostPolicy(code, limit)
	var current providerPostPolicy
	if json.Unmarshal(raw, &current) == nil {
		if providerPlanTier(code) != "" {
			p = current
		} else {
			p.Videos = current.Videos
			p.VideoSeconds = current.VideoSeconds
			p.VideoBytes = current.VideoBytes
			p.ProviderVideos = current.ProviderVideos
			p.VideoUploadsPaused = current.VideoUploadsPaused
		}
	}
	// Jobs have a separate active allowance, including one free place on legacy plans.
	p.JobLimit = 1
	switch providerPlanTier(code) {
	case "gold":
		p.JobLimit = 5
	case "diamond":
		p.JobLimit = 10
	}
	return p
}
