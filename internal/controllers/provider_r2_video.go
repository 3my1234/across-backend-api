package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"across/backend/internal/config"
	"across/backend/internal/storage"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Cloudflare R2 provider videos. The phone sends the video in one signed upload to a
// private R2 bucket. The media worker turns it into up to three sizes (360p, 540p and
// 720p) with the ATL logo, saves them to the public video bucket, and the app plays
// them as HLS like a Stream video. A super admin chooses in the admin whether new
// videos go to Stream or R2; named trial accounts can use R2 first. Apps that do not
// offer a single signed upload ("put") always stay on Stream.

const (
	r2KeyPrefix     = "r2/"
	r2UploadWindow  = 2 * time.Hour
	r2StatusSpacing = 2 * time.Second
	r2VideoFolder   = "v/"
)

// r2Rungs are the sizes made for each video, by the short side of the picture. A size is
// made only when the original is at least that sharp (360p always), so 1080p appears only
// for 1080p-or-better uploads. Players pick the size their connection can carry.
var r2Rungs = []struct {
	short   int
	maxrate string
	bufsize string
}{{360, "700k", "1400k"}, {540, "1300k", "2600k"}, {720, "2100k", "4200k"}, {1080, "4000k", "8000k"}}

func r2Clients(cfg config.Config) (upload, video *storage.S3) {
	if !cfg.R2Configured() {
		return nil, nil
	}
	return storage.NewR2(cfg, cfg.R2UploadBucket, ""), storage.NewR2(cfg, cfg.R2VideoBucket, cfg.R2VideoPublicBase)
}

func offersPut(methods []string) bool {
	for _, method := range methods {
		if method == "put" {
			return true
		}
	}
	return false
}

// useR2 reports whether this person's next video goes to R2.
func useR2(ctx context.Context, db *pgxpool.Pool, cfg config.Config, userID string, methods []string) bool {
	if !cfg.R2Configured() || !offersPut(methods) {
		return false
	}
	var yes bool
	err := db.QueryRow(ctx, `SELECT video_backend='r2' OR $1::uuid=ANY(r2_trial_user_ids) FROM provider_video_launch_policy WHERE singleton`, userID).Scan(&yes)
	return err == nil && yes
}

// r2VideoUpload hands the phone one signed upload for the private bucket. The daily
// and pending limits were already checked by reserveStreamVideo.
// eventVideoSeconds: event videos may be two minutes whatever the plan allows for
// product and service videos (owner decision, 20 Dec 2026).
const eventVideoSeconds = 120

// uploadSeconds is the length this upload may have: fixed when it started (events), or
// else the plan's length.
func uploadSeconds(ctx context.Context, db *pgxpool.Pool, key string, plan int) int {
	var fixed *int
	if db.QueryRow(ctx, `SELECT max_seconds FROM provider_video_uploads WHERE key=$1`, key).Scan(&fixed) == nil && fixed != nil && *fixed > 0 {
		return *fixed
	}
	return plan
}

func (m *ProviderMarketplaceController) r2VideoUpload(c *fiber.Ctx, provider string, length int64, seconds int, fixed *int) error {
	upload, _ := r2Clients(m.cfg)
	if upload == nil {
		return fiber.ErrServiceUnavailable
	}
	id := uuid.NewString()
	key := r2KeyPrefix + provider + "/" + id
	target, err := upload.PresignPutSizedAnyType(key, r2UploadWindow, length)
	if err != nil {
		return fiber.ErrServiceUnavailable
	}
	if _, err = m.db.Exec(c.UserContext(), `INSERT INTO provider_video_uploads(key,provider_id,asset_id,size_bytes,state,processing_mode,expires_at,max_seconds) VALUES($1,$2::uuid,$3::uuid,$4,'pending','background',clock_timestamp()+$5::interval,$6)`, key, provider, id, length, r2UploadWindow.String(), fixed); err != nil {
		return fiber.ErrServiceUnavailable
	}
	c.Set("Cache-Control", "private, no-store")
	return c.Status(201).JSON(fiber.Map{"key": key, "upload_url": target, "upload_method": "put", "max_duration_seconds": seconds, "expires_in_seconds": int(r2UploadWindow.Seconds())})
}

// refreshR2Upload notices a finished phone upload (the app calls nothing after a PUT)
// and puts it in the conversion queue. Checks R2 at most every couple of seconds.
func (m *ProviderMarketplaceController) refreshR2Upload(ctx context.Context, provider, key string) error {
	var state string
	var size int64
	var checked *time.Time
	var expired bool
	err := m.db.QueryRow(ctx, `SELECT state,size_bytes,stream_checked_at,expires_at<=clock_timestamp() FROM provider_video_uploads WHERE key=$1 AND provider_id=$2::uuid`, key, provider).Scan(&state, &size, &checked, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	upload, _ := r2Clients(m.cfg)
	if state != "pending" || upload == nil || (checked != nil && time.Since(*checked) < r2StatusSpacing) {
		return nil
	}
	if _, err = m.db.Exec(ctx, `UPDATE provider_video_uploads SET stream_checked_at=clock_timestamp() WHERE key=$1`, key); err != nil {
		return err
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	found, length, err := headObject(call, upload, key)
	if err != nil {
		return nil // a passing fault: the phone asks again
	}
	fail := func(code string) error {
		_, err := m.db.Exec(ctx, `UPDATE provider_video_uploads SET state='failed',error_code=$2 WHERE key=$1 AND state='pending'`, key, code)
		return err
	}
	if !found {
		if expired {
			return fail("stream_missing")
		}
		return nil
	}
	if length != size {
		return fail("upload_size_mismatch")
	}
	return queueR2Video(ctx, m.db, provider, key)
}

func headObject(ctx context.Context, bucket *storage.S3, key string) (bool, int64, error) {
	target, err := bucket.ObjectHeadURL(key, time.Minute)
	if err != nil {
		return false, 0, err
	}
	request, _ := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return false, 0, err
	}
	response.Body.Close()
	switch response.StatusCode {
	case 200:
		return true, response.ContentLength, nil
	case 404:
		return false, 0, nil
	}
	return false, 0, fmt.Errorf("head failed: %s", response.Status)
}

// queueR2Video moves a received upload into the conversion queue. When the queue is
// full or paused it stays received, and the phone's next status call tries again.
func queueR2Video(ctx context.Context, db *pgxpool.Pool, provider, key string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM provider_video_uploads WHERE key=$1 AND provider_id=$2::uuid FOR UPDATE`, key, provider).Scan(&state); err != nil || state != "pending" {
		return err
	}
	var paused bool
	var limit, queued int
	if err = tx.QueryRow(ctx, `SELECT uploads_paused,queue_limit FROM provider_video_launch_policy WHERE singleton`).Scan(&paused, &limit); err != nil {
		return err
	}
	var allowed bool
	if err = tx.QueryRow(ctx, `SELECT COALESCE((provider_current_benefits($1::uuid)->>'max_videos')::int>0,false)`, provider).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		_, err = tx.Exec(ctx, `UPDATE provider_video_uploads SET state='failed',error_code='allowance_changed' WHERE key=$1`, key)
		if err == nil {
			err = tx.Commit(ctx)
		}
		return err
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM provider_video_uploads WHERE processing_mode='background' AND state IN('queued','processing')`).Scan(&queued); err != nil {
		return err
	}
	if paused || queued >= limit {
		return nil
	}
	if _, err = tx.Exec(ctx, `UPDATE provider_video_uploads SET state='queued',available_at=clock_timestamp() WHERE key=$1`, key); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// runR2VideoJob converts one claimed R2 upload and publishes it. Errors go back to
// RunVideoMediaJob, which retries up to three times.
func runR2VideoJob(ctx context.Context, db *pgxpool.Pool, cfg config.Config, client *http.Client, job videoMediaJob, phase *string) error {
	upload, video := r2Clients(cfg)
	if upload == nil {
		return errors.New("r2 not configured")
	}
	m := &ProviderMarketplaceController{db: db, cfg: cfg, s3: storage.NewS3(cfg)}
	policy, err := m.postPolicy(ctx, job.provider)
	if err != nil {
		return errors.New("policy unavailable")
	}
	if policy.Videos == 0 || policy.VideoUploadsPaused {
		return errors.New("video allowance changed")
	}
	directory, err := os.MkdirTemp("", "atl-r2-video-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "input")
	output := filepath.Join(directory, "hls")
	*phase = "input_download"
	signed, err := upload.ObjectGetURL(job.key, time.Minute)
	if err != nil {
		return err
	}
	if err = downloadExact(ctx, client, signed, input, job.size); err != nil {
		return err
	}
	*phase = "verification_and_encoding"
	seconds := min(uploadSeconds(ctx, db, job.key, policy.VideoSeconds), maxPostVideoSeconds)
	duration, err := processR2Video(ctx, input, output, seconds)
	if err != nil {
		return err
	}
	files, total, err := listOutput(output)
	if err != nil {
		return err
	}
	if total > policy.VideoBytes {
		return errors.New("processed video exceeds plan size")
	}
	prefix := r2VideoFolder + job.provider + "/" + path.Base(job.key) + "/"
	*phase = "output_upload"
	// The playlists go last, so a video is never listed before its pieces exist.
	for _, file := range files {
		if err = putProcessedMedia(ctx, client, video, filepath.Join(output, filepath.FromSlash(file)), prefix+file, hlsMime(file)); err != nil {
			return err
		}
	}
	public, thumbnail := video.ObjectURL(prefix+"master.m3u8"), video.ObjectURL(prefix+"poster.jpg")
	*phase = "atomic_publication"
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT 1 FROM provider_organizations WHERE id=$1::uuid FOR UPDATE`, job.provider); err != nil {
		return err
	}
	var permitted bool
	if err = tx.QueryRow(ctx, `SELECT COALESCE((provider_current_benefits($1::uuid)->>'max_videos')::int>0,false) AND NOT uploads_paused AND $2::double precision<=max_seconds FROM provider_video_launch_policy WHERE singleton`, job.provider, duration).Scan(&permitted); err != nil {
		return err
	}
	if !permitted {
		return errors.New("allowance changed before publication")
	}
	tag, err := tx.Exec(ctx, `UPDATE provider_video_uploads SET state='complete',url=$3,thumbnail_url=$4,duration_seconds=$5,lease_until=NULL,error_code=NULL WHERE key=$1 AND claim_token=$2::uuid AND state='processing'`, job.key, job.token, public, thumbnail, duration)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("stale media claim")
	}
	if _, err = tx.Exec(ctx, `INSERT INTO provider_post_video_assets(url,provider_id,duration_seconds,size_bytes,thumbnail_url) VALUES($1,$2::uuid,$3,$4,$5)`, public, job.provider, duration, max(total, 1), thumbnail); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	// The original is no longer needed once the sizes are published.
	if target, e := upload.ObjectDeleteURL(job.key, time.Minute); e == nil {
		r, _ := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
		if response, e := client.Do(r); e == nil {
			response.Body.Close()
		}
	}
	return nil
}

func downloadExact(ctx context.Context, client *http.Client, signed, target string, size int64) error {
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, signed, nil)
	response, err := client.Do(request)
	if err != nil {
		return errors.New("input unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return errors.New("input unavailable")
	}
	file, err := os.Create(target)
	if err != nil {
		return err
	}
	copied, copyErr := io.Copy(file, io.LimitReader(response.Body, maxPostVideoBytes+1))
	if err = file.Close(); err == nil {
		err = copyErr
	}
	if err != nil || copied != size || copied > maxPostVideoBytes {
		return errors.New("input size mismatch")
	}
	return nil
}

// listOutput returns the files to publish (pieces first, playlists last) and their total size.
func listOutput(root string) ([]string, int64, error) {
	var files []string
	var total int64
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(relative))
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(files) == 0 || len(files) > 400 {
		return nil, 0, errors.New("unexpected video output")
	}
	rank := func(name string) int {
		switch {
		case name == "master.m3u8":
			return 2
		case strings.HasSuffix(name, ".m3u8"):
			return 1
		}
		return 0
	}
	sort.SliceStable(files, func(i, j int) bool {
		if rank(files[i]) != rank(files[j]) {
			return rank(files[i]) < rank(files[j])
		}
		return files[i] < files[j]
	})
	return files, total, nil
}

func hlsMime(name string) string {
	switch path.Ext(name) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".ts":
		return "video/mp2t"
	case ".jpg":
		return "image/jpeg"
	}
	return "application/octet-stream"
}

// r2RungsFor picks the sizes for a picture whose short side is `short` pixels: every
// size up to the original, and always at least the smallest.
func r2RungsFor(short int) []int {
	var picked []int
	for i, rung := range r2Rungs {
		if rung.short <= short || i == 0 {
			picked = append(picked, i)
		}
	}
	return picked
}

// processR2Video checks the upload, adds the ATL logo for the last three seconds and
// writes an HLS folder: master.m3u8, one folder per size, and poster.jpg. It returns
// the length in seconds.
func processR2Video(ctx context.Context, input, output string, maxSeconds int) (float64, error) {
	probe, err := inspectProcessingVideo(ctx, input)
	if err != nil {
		return 0, err
	}
	duration, err := parseSeconds(probe.Format.Duration)
	if err != nil || duration > float64(maxSeconds) {
		return 0, errors.New("video duration exceeds plan")
	}
	short, audio, found := 0, false, false
	for _, stream := range probe.Streams {
		switch stream.Type {
		case "video":
			if found {
				continue
			}
			found = true
			if stream.Width < 1 || stream.Height < 1 || stream.Width > 8192 || stream.Height > 8192 || int64(stream.Width)*int64(stream.Height) > 35000000 {
				return 0, errors.New("video dimensions exceed decode bound")
			}
			short = min(stream.Width, stream.Height)
		case "audio":
			audio = true
		}
	}
	if !found {
		return 0, errors.New("video stream missing")
	}
	if err = os.MkdirAll(output, 0o700); err != nil {
		return 0, err
	}
	logo := filepath.Join(filepath.Dir(output), "atl-brand.png")
	if err = os.WriteFile(logo, videoBrandLogo, 0o600); err != nil {
		return 0, err
	}
	defer os.Remove(logo)
	rungs := r2RungsFor(short)
	logoWidth := max(8, min(160, short/4))
	var filter strings.Builder
	fmt.Fprintf(&filter, "[0:v:0]fps=30,setsar=1[base];[1:v:0]scale=%d:%d[brand];[base][brand]overlay=x=W-w-W*0.02:y=H-h-H*0.02:enable='gte(t,%.3f)':eof_action=repeat[marked];[marked]split=%d", logoWidth, logoWidth, math.Max(0, duration-3), len(rungs))
	for i := range rungs {
		fmt.Fprintf(&filter, "[s%d]", i)
	}
	var outputs, streamMap []string
	for i, index := range rungs {
		rung := r2Rungs[index]
		// The short side becomes the rung size whichever way the phone was held.
		fmt.Fprintf(&filter, ";[s%d]scale=w='if(gte(iw,ih),-2,trunc(min(%d,iw)/2)*2)':h='if(gte(iw,ih),trunc(min(%d,ih)/2)*2,-2)',setsar=1[v%d]", i, rung.short, rung.short, i)
		outputs = append(outputs, "-map", fmt.Sprintf("[v%d]", i))
		entry := fmt.Sprintf("v:%d", i)
		if audio {
			outputs = append(outputs, "-map", "0:a:0")
			entry += fmt.Sprintf(",a:%d", i)
		}
		streamMap = append(streamMap, entry+fmt.Sprintf(",name:%dp", rung.short))
		outputs = append(outputs, fmt.Sprintf("-maxrate:v:%d", i), rung.maxrate, fmt.Sprintf("-bufsize:v:%d", i), rung.bufsize)
	}
	args := []string{"-nostdin", "-v", "error", "-y", "-filter_complex_threads", "1", "-protocol_whitelist", "file", "-f", "mov", "-i", input, "-i", logo, "-filter_complex", filter.String()}
	args = append(args, outputs...)
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1",
		"-c:v", "libx264", "-threads", "1", "-preset", "veryfast", "-crf", "23", "-profile:v", "main", "-pix_fmt", "yuv420p",
		"-g", "60", "-keyint_min", "60", "-sc_threshold", "0")
	if audio {
		args = append(args, "-c:a", "aac", "-b:a", "96k", "-ac", "2")
	}
	args = append(args, "-f", "hls", "-hls_time", "4", "-hls_playlist_type", "vod", "-hls_flags", "independent_segments",
		"-hls_segment_filename", filepath.ToSlash(output)+"/%v/s%03d.ts", "-master_pl_name", "master.m3u8",
		"-var_stream_map", strings.Join(streamMap, " "), filepath.ToSlash(output)+"/%v/index.m3u8")
	if err = runQuiet(ctx, "ffmpeg", args...); err != nil {
		return 0, errors.New("video encoding failed")
	}
	// Check every size before publication rather than trusting the encoder's exit.
	top := ""
	for _, index := range rungs {
		folder := fmt.Sprintf("%dp", r2Rungs[index].short)
		playlist := filepath.Join(output, folder, "index.m3u8")
		length, err := checkHLSRung(ctx, playlist, r2Rungs[index].short)
		if err != nil {
			return 0, err
		}
		if length > float64(maxSeconds)+1 {
			return 0, errors.New("processed video exceeds plan duration")
		}
		top = playlist
	}
	if _, err = os.Stat(filepath.Join(output, "master.m3u8")); err != nil {
		return 0, errors.New("video playlist missing")
	}
	if err = runQuiet(ctx, "ffmpeg", "-nostdin", "-v", "error", "-threads", "1", "-protocol_whitelist", "file", "-i", top, "-f", "null", "-"); err != nil {
		return 0, errors.New("encoded video is not playable")
	}
	if err = runQuiet(ctx, "ffmpeg", "-nostdin", "-v", "error", "-y", "-threads", "1", "-protocol_whitelist", "file", "-i", top, "-frames:v", "1", "-vf", "scale=w='min(720,iw)':h='min(720,ih)':force_original_aspect_ratio=decrease", "-map_metadata", "-1", filepath.Join(output, "poster.jpg")); err != nil {
		return 0, errors.New("video thumbnail failed")
	}
	return math.Min(duration, float64(maxSeconds)), nil
}

func parseSeconds(raw string) (float64, error) {
	var value float64
	if _, err := fmt.Sscan(raw, &value); err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0, errors.New("invalid duration")
	}
	return value, nil
}

func runQuiet(ctx context.Context, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	command.WaitDelay = 5 * time.Second
	return command.Run()
}

// checkHLSRung confirms one size is H.264, no larger than its rung, at most 30 frames a
// second, and returns its length.
func checkHLSRung(ctx context.Context, playlist string, short int) (float64, error) {
	command := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-show_entries", "format=duration:stream=codec_type,codec_name,width,height,avg_frame_rate", "-of", "json", playlist)
	command.WaitDelay = 5 * time.Second
	raw, err := command.Output()
	if err != nil {
		return 0, errors.New("encoded video is not readable")
	}
	var probe processingVideoProbe
	if err = json.Unmarshal(raw, &probe); err != nil {
		return 0, errors.New("encoded video is not readable")
	}
	video := false
	for _, stream := range probe.Streams {
		if stream.Type != "video" {
			continue
		}
		video = true
		if stream.Codec != "h264" || min(stream.Width, stream.Height) > short || max(stream.Width, stream.Height) > 1920 || rationalFPS(stream.FPS) > 30.01 {
			return 0, errors.New("invalid encoded video")
		}
	}
	if !video {
		return 0, errors.New("encoded video missing")
	}
	return parseSeconds(probe.Format.Duration)
}

// httpsOnly keeps a cover picture only when it is a full https address.
func httpsOnly(raw string) string {
	if strings.HasPrefix(raw, "https://") {
		return raw
	}
	return ""
}
