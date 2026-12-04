-- A Town Hall request can carry one short video (up to 60 seconds) uploaded straight
-- to Cloudflare Stream. Additive only.
ALTER TABLE town_hall_requests
 ADD COLUMN IF NOT EXISTS video_url text NOT NULL DEFAULT '',
 ADD COLUMN IF NOT EXISTS video_thumbnail_url text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS town_hall_video_uploads (
 key text PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 stream_uid text NOT NULL UNIQUE,
 state text NOT NULL DEFAULT 'processing' CHECK (state IN ('processing','complete','failed')),
 url text NOT NULL DEFAULT '',
 thumbnail_url text NOT NULL DEFAULT '',
 duration_seconds numeric,
 size_bytes bigint,
 error_code text,
 room_id uuid,
 created_at timestamptz NOT NULL DEFAULT now(),
 expires_at timestamptz NOT NULL,
 checked_at timestamptz,
 deleted_at timestamptz
);
CREATE INDEX IF NOT EXISTS town_hall_video_uploads_by_user ON town_hall_video_uploads(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS town_hall_video_uploads_live ON town_hall_video_uploads(created_at) WHERE deleted_at IS NULL;
