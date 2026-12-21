-- Product/service video length by plan (owner decision 21 Dec 2026):
-- Free/Bronze 60 s, Silver 90 s, Gold 2 min, Diamond 3 min. Events stay 2 min for
-- everyone (set per upload, migration 151). Videos already uploaded are untouched.
ALTER TABLE provider_video_launch_policy ADD COLUMN IF NOT EXISTS silver_max_seconds integer NOT NULL DEFAULT 90 CHECK (silver_max_seconds BETWEEN 5 AND 600);
ALTER TABLE provider_video_launch_policy ADD COLUMN IF NOT EXISTS basic_max_seconds integer NOT NULL DEFAULT 60 CHECK (basic_max_seconds BETWEEN 5 AND 600);

CREATE OR REPLACE FUNCTION provider_tier_benefits(tier text)
 RETURNS jsonb
 LANGUAGE sql
 STABLE
AS $function$
SELECT jsonb_build_object('post_limit',CASE tier WHEN 'bronze' THEN 3 WHEN 'silver' THEN 10 WHEN 'gold' THEN 25 WHEN 'diamond' THEN 60 ELSE 1 END,
 'max_images',CASE tier WHEN 'bronze' THEN 3 WHEN 'silver' THEN 5 WHEN 'gold' THEN 8 WHEN 'diamond' THEN 12 ELSE 1 END,
 'max_videos',CASE WHEN tier='diamond' THEN policy.diamond_videos_per_listing WHEN tier='gold' AND policy.gold_enabled THEN policy.gold_videos_per_listing ELSE 0 END,
 'max_video_seconds',CASE tier WHEN 'diamond' THEN policy.diamond_max_seconds WHEN 'gold' THEN policy.gold_max_seconds WHEN 'silver' THEN policy.silver_max_seconds ELSE policy.basic_max_seconds END,
 'max_provider_videos',CASE tier WHEN 'diamond' THEN policy.diamond_provider_videos WHEN 'gold' THEN policy.gold_provider_videos ELSE policy.videos_per_provider END,
 'video_watch_minutes',CASE tier WHEN 'diamond' THEN policy.diamond_watch_minutes WHEN 'gold' THEN policy.gold_watch_minutes ELSE 0 END,
 'max_video_bytes',policy.max_upload_bytes,'video_uploads_paused',policy.uploads_paused,
 'town_hall',tier IN('bronze','silver','gold','diamond'),
 'town_hall_room_limit',CASE tier WHEN 'bronze' THEN 3 WHEN 'silver' THEN 5 WHEN 'gold' THEN 8 WHEN 'diamond' THEN 10 ELSE 0 END,
 'promotional_weight',CASE tier WHEN 'silver' THEN 2 WHEN 'gold' THEN 3 WHEN 'diamond' THEN 5 ELSE 1 END,
 'visibility',CASE tier WHEN 'bronze' THEN 'basic' WHEN 'silver' THEN 'standard' WHEN 'gold' THEN 'enhanced' WHEN 'diamond' THEN 'premium' ELSE 'limited' END,
 'combined_limit',true,'direct_messaging',true,'recommended',true,'town_hall_search',tier IN('bronze','silver','gold','diamond')) FROM provider_video_launch_policy policy WHERE singleton;
$function$;

-- During the free launch, a plan without its own videos gets the launch length or
-- its plan length, whichever is longer (Silver: 90 s; everyone else: 60 s).
CREATE OR REPLACE FUNCTION provider_current_benefits(provider uuid) RETURNS jsonb LANGUAGE sql STABLE AS $$
 WITH plan AS (SELECT provider_current_benefits_before_jobs(provider) b),
 launch AS (SELECT l.*,COALESCE((SELECT p.is_active AND p.verification_status='approved' FROM provider_organizations p WHERE p.id=provider),false) approved FROM active_launch l)
 SELECT plan.b||jsonb_build_object('active_job_limit',provider_active_job_limit(provider),'active_jobs_used',
  (SELECT count(*) FROM provider_jobs WHERE provider_id=provider AND status='published' AND deadline>clock_timestamp()),
  'daily_video_uploads',(SELECT daily_upload_limit FROM provider_video_launch_policy WHERE singleton),'free_launch',launch.singleton IS NOT NULL)
 ||CASE WHEN launch.singleton IS NULL THEN '{}'::jsonb ELSE jsonb_build_object(
  'post_limit',GREATEST((plan.b->>'post_limit')::int,launch.post_limit),
  'max_images',GREATEST((plan.b->>'max_images')::int,launch.max_images)) END
 ||CASE WHEN launch.approved THEN jsonb_build_object(
  'max_videos',GREATEST((plan.b->>'max_videos')::int,launch.videos_per_listing),
  'video_watch_minutes',GREATEST((plan.b->>'video_watch_minutes')::int,launch.video_watch_minutes),
  'town_hall',(plan.b->>'town_hall')::boolean OR launch.town_hall_rooms>0,
  'town_hall_search',(plan.b->>'town_hall_search')::boolean OR launch.town_hall_rooms>0,
  'town_hall_room_limit',GREATEST((plan.b->>'town_hall_room_limit')::int,launch.town_hall_rooms)) ELSE '{}'::jsonb END
 -- Length, shelf and daily limits come from the launch unless the plan itself has videos.
 ||CASE WHEN launch.approved AND (plan.b->>'max_videos')::int=0 THEN jsonb_build_object(
  'max_video_seconds',GREATEST((plan.b->>'max_video_seconds')::int,launch.video_seconds),'max_provider_videos',launch.max_provider_videos,'daily_video_uploads',launch.daily_videos)
 WHEN launch.approved THEN jsonb_build_object(
  'max_video_seconds',GREATEST((plan.b->>'max_video_seconds')::int,launch.video_seconds),
  'max_provider_videos',GREATEST((plan.b->>'max_provider_videos')::int,launch.max_provider_videos)) ELSE '{}'::jsonb END
 FROM plan LEFT JOIN launch ON true WHERE plan.b IS NOT NULL;
$$;
