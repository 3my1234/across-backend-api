-- Where new provider videos are kept, chosen by a super admin: Cloudflare Stream (as
-- today) or ATL's own Cloudflare R2 storage. It starts on Stream. Named trial accounts
-- can use R2 first. Additive only: existing videos, plans and limits are unchanged.
ALTER TABLE provider_video_launch_policy
 ADD COLUMN video_backend text NOT NULL DEFAULT 'stream' CHECK(video_backend IN('stream','r2')),
 ADD COLUMN r2_trial_user_ids uuid[] NOT NULL DEFAULT '{}' CHECK(cardinality(r2_trial_user_ids)<=50),
 -- Finished videos that no listing uses are reported after this many days. They are
 -- deleted only once a super admin has looked at the report and turned deletion on.
 ADD COLUMN unused_video_days integer NOT NULL DEFAULT 30 CHECK(unused_video_days BETWEEN 7 AND 365),
 ADD COLUMN unused_video_delete boolean NOT NULL DEFAULT false;

-- When a finished video stopped being used by any listing (NULL while it is in use).
ALTER TABLE provider_video_uploads ADD COLUMN unused_since timestamptz;
CREATE INDEX provider_video_unused ON provider_video_uploads(unused_since) WHERE unused_since IS NOT NULL AND stream_deleted_at IS NULL;
CREATE INDEX provider_video_r2_open ON provider_video_uploads(expires_at) WHERE key LIKE 'r2/%' AND state<>'complete' AND stream_deleted_at IS NULL;

-- Cover pictures travel with the video, so adverts can show one before it plays.
ALTER TABLE provider_post_video_assets ADD COLUMN thumbnail_url text CHECK(thumbnail_url IS NULL OR thumbnail_url LIKE 'https://%');
UPDATE provider_post_video_assets a SET thumbnail_url=u.thumbnail_url
FROM provider_video_uploads u WHERE u.url=a.url AND u.state='complete' AND u.thumbnail_url LIKE 'https://%';
