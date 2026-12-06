package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"io"
	"net/http"
	"os"
	"time"

	"across/backend/internal/config"
	"across/backend/internal/storage"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BackfillImage is one original picture and the small versions made from it.
type BackfillImage struct {
	Provider    string `json:"provider_id"`
	Scope       string `json:"scope"`
	Original    string `json:"original"`
	Display     string `json:"display,omitempty"`
	Thumbnail   string `json:"thumbnail,omitempty"`
	BytesBefore int    `json:"bytes_before"`
	BytesAfter  int64  `json:"bytes_after,omitempty"`
	Skipped     string `json:"skipped,omitempty"`
}

// BackfillProviderImages makes the same display/thumbnail versions as new uploads for
// pictures uploaded before processing existed. It never deletes or changes the
// originals and never edits listings: it only stores the new versions, records them
// as provider image assets and writes one JSON line per picture so the links can be
// swapped separately. Without apply it only measures.
func BackfillProviderImages(ctx context.Context, db *pgxpool.Pool, cfg config.Config, apply bool, out io.Writer) error {
	s3 := storage.NewS3(cfg)
	if !s3.Configured() {
		return errors.New("storage is not configured")
	}
	var quality int
	if err := db.QueryRow(ctx, `SELECT image_quality FROM provider_video_launch_policy WHERE singleton`).Scan(&quality); err != nil {
		return err
	}
	rows, err := db.Query(ctx, `
 SELECT DISTINCT provider_id::text,scope,url FROM (
  SELECT provider_id,'listing' scope,unnest(image_urls) url FROM products WHERE moderation_status<>'archived'
  UNION ALL SELECT provider_id,'listing',unnest(media_urls) FROM provider_listings WHERE status<>'archived'
  UNION ALL SELECT id,'logo',logo_url FROM provider_organizations WHERE COALESCE(logo_url,'')<>''
  UNION ALL SELECT id,'banner',banner_url FROM provider_organizations WHERE COALESCE(banner_url,'')<>''
 ) t WHERE provider_id IS NOT NULL AND url ~* '\.(jpe?g|png|webp)$' AND NOT EXISTS(SELECT 1 FROM provider_image_assets a WHERE a.url=t.url)
 ORDER BY 1,2,3`)
	if err != nil {
		return err
	}
	var targets []BackfillImage
	for rows.Next() {
		var item BackfillImage
		if err = rows.Scan(&item.Provider, &item.Scope, &item.Original); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, item)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	client := &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	encoder := json.NewEncoder(out)
	for _, item := range targets {
		item = backfillOne(ctx, db, s3, client, item, quality, apply)
		if err = encoder.Encode(item); err != nil {
			return err
		}
	}
	return nil
}

func backfillOne(parent context.Context, db *pgxpool.Pool, s3 *storage.S3, client *http.Client, item BackfillImage, quality int, apply bool) BackfillImage {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	key := s3.KeyFromURL(item.Original)
	if key == "" {
		item.Skipped = "not in our storage"
		return item
	}
	signed, err := s3.ObjectGetURL(key, 5*time.Minute)
	if err != nil {
		item.Skipped = "could not sign"
		return item
	}
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, signed, nil)
	response, err := client.Do(request)
	if err != nil || response.StatusCode != 200 {
		if response != nil {
			response.Body.Close()
		}
		item.Skipped = "original unavailable"
		return item
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxProviderImageBytes+1))
	response.Body.Close()
	item.BytesBefore = len(data)
	if err != nil || len(data) > maxProviderImageBytes {
		item.Skipped = "original too large or unreadable"
		return item
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	mime := map[string]string{"jpeg": "image/jpeg", "png": "image/png", "webp": "image/webp"}[format]
	if err != nil || mime == "" {
		item.Skipped = "not a supported picture"
		return item
	}
	if !apply {
		return item
	}
	directory, err := os.MkdirTemp("", "atl-image-backfill-")
	if err != nil {
		item.Skipped = "no temporary space"
		return item
	}
	defer os.RemoveAll(directory)
	variants, width, height, err := processProviderImage(ctx, directory, data, mime, item.Scope, quality)
	if err != nil {
		item.Skipped = err.Error()
		return item
	}
	var stored int64
	for _, variant := range variants {
		info, statErr := os.Stat(variant.path)
		if statErr != nil {
			item.Skipped = "output missing"
			return item
		}
		stored += info.Size()
	}
	token := uuid.NewString()
	urls := map[string]string{}
	for _, variant := range variants {
		extension := variant.extension
		if variant.kind == "display" {
			extension = variants[2].extension + extension
		}
		key := "user-uploads/providers/" + item.Provider + "/" + item.Scope + "/" + token + "." + variant.kind + extension
		if err = putProcessedMedia(ctx, client, s3, variant.path, key, variant.mime); err != nil {
			item.Skipped = "upload failed"
			return item
		}
		urls[variant.kind] = s3.ObjectURL(key)
	}
	if _, err = db.Exec(ctx, `INSERT INTO provider_image_assets(url,provider_id,thumbnail_url,fallback_url,width,height,size_bytes) VALUES($1,$2::uuid,$3,$4,$5,$6,$7)`,
		urls["display"], item.Provider, urls["thumbnail"], urls["fallback"], width, height, stored); err != nil {
		item.Skipped = "could not record"
		return item
	}
	item.Display, item.Thumbnail, item.BytesAfter = urls["display"], urls["thumbnail"], stored
	return item
}
