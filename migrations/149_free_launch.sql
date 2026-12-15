-- Free launch switch, video limits and traffic protections.
--
-- One settings row turns the free launch on for every approved business at once. No
-- subscription rows are written, so paid plans, payments and reports stay exactly as
-- they are and wake up again when the launch ends. It is created OFF.
CREATE TABLE launch_program (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 enabled boolean NOT NULL DEFAULT false,
 starts_at timestamptz NOT NULL DEFAULT now(),
 ends_at timestamptz,
 post_limit integer NOT NULL DEFAULT 10 CHECK(post_limit BETWEEN 1 AND 100),
 max_images integer NOT NULL DEFAULT 5 CHECK(max_images BETWEEN 1 AND 12),
 videos_per_listing integer NOT NULL DEFAULT 2 CHECK(videos_per_listing BETWEEN 0 AND 5),
 max_provider_videos integer NOT NULL DEFAULT 10 CHECK(max_provider_videos BETWEEN 0 AND 100),
 video_seconds integer NOT NULL DEFAULT 60 CHECK(video_seconds BETWEEN 5 AND 180),
 daily_videos integer NOT NULL DEFAULT 2 CHECK(daily_videos BETWEEN 1 AND 50),
 video_watch_minutes integer NOT NULL DEFAULT 2000 CHECK(video_watch_minutes BETWEEN 0 AND 1000000),
 town_hall_rooms integer NOT NULL DEFAULT 5 CHECK(town_hall_rooms BETWEEN 0 AND 20),
 updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK(ends_at IS NULL OR ends_at>starts_at)
);
INSERT INTO launch_program(singleton) VALUES(true);
-- One row while the free launch is running, none otherwise.
CREATE VIEW active_launch AS SELECT * FROM launch_program WHERE enabled AND starts_at<=now() AND (ends_at IS NULL OR ends_at>now());

-- How busy ATL is right now, and what to do about it. The API servers keep the
-- measured columns current; the settings are changed only by a super admin.
CREATE TABLE service_load (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 capacity_rps integer NOT NULL DEFAULT 120 CHECK(capacity_rps BETWEEN 10 AND 100000),
 slowdown integer CHECK(slowdown IN(1,2,4)),
 queue_enabled boolean NOT NULL DEFAULT true,
 monthly_video_minutes integer NOT NULL DEFAULT 50000 CHECK(monthly_video_minutes BETWEEN 0 AND 100000000),
 online_people integer NOT NULL DEFAULT 0,
 requests_per_second numeric NOT NULL DEFAULT 0,
 auto_slowdown integer NOT NULL DEFAULT 1,
 slowdown_changed_at timestamptz NOT NULL DEFAULT now(),
 queue_active boolean NOT NULL DEFAULT false,
 video_minutes numeric NOT NULL DEFAULT 0,
 video_checked_at timestamptz,
 measured_at timestamptz
);
INSERT INTO service_load(singleton) VALUES(true);
CREATE INDEX discovery_video_watch_day ON discovery_video_watch(day) INCLUDE(watched_ms);

-- Customer-facing identity, unchanged from migration 137 except that the free launch
-- counts as access for approved businesses. The badge still comes only from a plan.
CREATE OR REPLACE VIEW provider_public_identity AS
SELECT p.id provider_id,p.business_name name,COALESCE(NULLIF(p.logo_url,''),(SELECT u.avatar_url FROM users u WHERE u.id=p.owner_user_id),'') avatar_url,
 (p.is_active AND p.verification_status='approved' AND NOT EXISTS(SELECT 1 FROM user_safety_holds h WHERE h.user_id=p.owner_user_id AND h.cleared_at IS NULL)) verified,
 (COALESCE(s.paid_active,false) OR (p.is_active AND p.verification_status='approved' AND (SELECT count(*)>0 FROM active_launch))) paid_active,
 CASE WHEN p.is_active AND p.verification_status='approved' THEN COALESCE(s.badge_tier,'') ELSE '' END badge_tier,
 GREATEST(CASE WHEN s.paid_active THEN GREATEST(s.listing_limit,COALESCE((SELECT max(slot) FROM (
 SELECT plan_slot slot FROM products WHERE provider_id=p.id AND moderation_status='approved' AND published_at IS NOT NULL
 UNION ALL SELECT plan_slot FROM provider_listings WHERE provider_id=p.id AND status='approved' AND published_at IS NOT NULL) existing),1)) ELSE 1 END,
 CASE WHEN p.is_active AND p.verification_status='approved' THEN (SELECT post_limit FROM active_launch) END)::int listing_limit
FROM provider_organizations p LEFT JOIN LATERAL (
 SELECT true paid_active,plan.badge_tier,plan.listing_limit FROM provider_subscriptions sub JOIN provider_subscription_plans plan ON plan.id=sub.plan_id
 WHERE sub.provider_id=p.id AND sub.status='active' AND sub.current_period_end>now() AND(sub.starts_at IS NULL OR sub.starts_at<=now())
 AND (sub.billing_provider='free_month' OR EXISTS(SELECT 1 FROM provider_subscription_payments pay WHERE pay.subscription_id=sub.id AND pay.currency_code='NGN' AND pay.amount>0))
 ORDER BY sub.billing_provider='free_month',sub.current_period_end DESC,sub.created_at DESC,sub.id DESC LIMIT 1
) s ON true;

-- Each business gets the better of its own plan and the free launch. A business that
-- is still waiting for approval can prepare its listings; videos and Town Hall open
-- with approval.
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
  'max_video_seconds',launch.video_seconds,'max_provider_videos',launch.max_provider_videos,'daily_video_uploads',launch.daily_videos)
 WHEN launch.approved THEN jsonb_build_object(
  'max_video_seconds',GREATEST((plan.b->>'max_video_seconds')::int,launch.video_seconds),
  'max_provider_videos',GREATEST((plan.b->>'max_provider_videos')::int,launch.max_provider_videos)) ELSE '{}'::jsonb END
 FROM plan LEFT JOIN launch ON true WHERE plan.b IS NOT NULL;
$$;

-- Same checks as before, now reading the current allowance instead of the badge alone.
CREATE OR REPLACE FUNCTION enforce_provider_listing_capacity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE cap integer; used integer; provider uuid; allowance jsonb; max_images integer; max_videos integer; images jsonb; videos jsonb; item jsonb; previous jsonb; row_data jsonb;
BEGIN
 provider:=NEW.provider_id;IF provider IS NULL THEN RETURN NEW;END IF;
 IF TG_OP='UPDATE' AND NEW.provider_id IS DISTINCT FROM OLD.provider_id THEN RAISE EXCEPTION 'Your plan listing owner cannot be changed.' USING ERRCODE='23514';END IF;
 PERFORM 1 FROM provider_organizations WHERE id=provider FOR UPDATE;
 allowance:=provider_current_benefits(provider);
 cap:=(allowance->>'post_limit')::int;
 IF cap IS NULL THEN RAISE EXCEPTION 'Provider profile is required';END IF;
 row_data:=to_jsonb(NEW);previous:=CASE WHEN TG_OP='UPDATE' THEN to_jsonb(OLD) ELSE '{}'::jsonb END;
 IF TG_OP='INSERT' OR (COALESCE(previous->>'status',previous->>'moderation_status')='archived' AND COALESCE(row_data->>'status',row_data->>'moderation_status')<>'archived') THEN
  SELECT (SELECT count(*) FROM products WHERE provider_id=provider AND moderation_status<>'archived' AND id<>NEW.id)+(SELECT count(*) FROM provider_listings WHERE provider_id=provider AND status<>'archived' AND id<>NEW.id) INTO used;
  IF used>=cap THEN RAISE EXCEPTION 'Your plan post limit has been reached. Products and services share one limit. Archive a post to add another.' USING ERRCODE='23514';END IF;
 END IF;
 max_images:=(allowance->>'max_images')::int;
 max_videos:=(allowance->>'max_videos')::int;
 images:=COALESCE(row_data->'image_urls',row_data->'media_urls','[]'::jsonb);
 videos:=COALESCE(row_data#>'{attributes,video_urls}',row_data#>'{factory_details,video_urls}','[]'::jsonb);
 -- Preserve existing records. New media or resubmission must meet today's plan.
 IF TG_OP='INSERT' OR row_data->'image_urls' IS DISTINCT FROM previous->'image_urls' OR row_data->'media_urls' IS DISTINCT FROM previous->'media_urls' OR row_data#>'{attributes,video_urls}' IS DISTINCT FROM previous#>'{attributes,video_urls}' OR row_data#>'{factory_details,video_urls}' IS DISTINCT FROM previous#>'{factory_details,video_urls}' THEN
  IF jsonb_typeof(images)<>'array' OR (jsonb_array_length(images)>max_images AND (TG_OP='INSERT' OR NOT(images <@ COALESCE(previous->'image_urls',previous->'media_urls','[]'::jsonb)) OR jsonb_array_length(images)>jsonb_array_length(COALESCE(previous->'image_urls',previous->'media_urls','[]'::jsonb)))) THEN RAISE EXCEPTION 'Your plan allows at most % image(s) per post.',max_images USING ERRCODE='23514';END IF;
  IF jsonb_typeof(videos)<>'array' OR (jsonb_array_length(videos)>max_videos AND (TG_OP='INSERT' OR NOT(videos <@ COALESCE(previous#>'{attributes,video_urls}',previous#>'{factory_details,video_urls}','[]'::jsonb)) OR jsonb_array_length(videos)>jsonb_array_length(COALESCE(previous#>'{attributes,video_urls}',previous#>'{factory_details,video_urls}','[]'::jsonb)))) THEN RAISE EXCEPTION 'Your plan allows at most % video(s) per post.',max_videos USING ERRCODE='23514';END IF;
  FOR item IN SELECT value FROM jsonb_array_elements(videos) WHERE NOT(COALESCE(previous#>'{attributes,video_urls}','[]'::jsonb) @> jsonb_build_array(value) OR COALESCE(previous#>'{factory_details,video_urls}','[]'::jsonb) @> jsonb_build_array(value)) OR TG_OP='INSERT' LOOP
   IF NOT EXISTS(SELECT 1 FROM provider_post_video_assets a WHERE a.provider_id=provider AND a.url=item#>>'{}' AND a.duration_seconds<=(allowance->>'max_video_seconds')::int) THEN RAISE EXCEPTION 'Your plan requires verified videos within your current duration allowance. Upload the video again.' USING ERRCODE='23514';END IF;
  END LOOP;
 END IF;
 IF TG_OP='UPDATE' AND previous->>'published_at' IS NULL AND COALESCE(row_data->>'status',row_data->>'moderation_status') IN('pending','approved') AND COALESCE(row_data->>'status',row_data->>'moderation_status') IS DISTINCT FROM COALESCE(previous->>'status',previous->>'moderation_status') THEN
  SELECT (SELECT count(*) FROM products WHERE provider_id=provider AND moderation_status<>'archived' AND id<>NEW.id)+(SELECT count(*) FROM provider_listings WHERE provider_id=provider AND status<>'archived' AND id<>NEW.id)+1 INTO used;
  IF used>cap THEN RAISE EXCEPTION 'Your plan listing limit is exceeded. Archive listings before publishing another listing.' USING ERRCODE='23514';END IF;
 END IF;
 RETURN NEW;
END;$function$;
CREATE OR REPLACE FUNCTION enforce_provider_video_launch_policy()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE provider uuid; row_data jsonb; previous jsonb; videos jsonb; old_videos jsonb;
 added boolean; active_now boolean; was_active boolean; used integer; allowance jsonb; item jsonb;
BEGIN
 provider:=NEW.provider_id; IF provider IS NULL THEN RETURN NEW; END IF;
 row_data:=to_jsonb(NEW); previous:=CASE WHEN TG_OP='UPDATE' THEN to_jsonb(OLD) ELSE '{}'::jsonb END;
 videos:=COALESCE(row_data#>'{factory_details,video_urls}',row_data#>'{attributes,video_urls}','[]'::jsonb);
 old_videos:=COALESCE(previous#>'{factory_details,video_urls}',previous#>'{attributes,video_urls}','[]'::jsonb);
 IF jsonb_typeof(videos)<>'array' THEN RAISE EXCEPTION 'Your plan requires a video array.' USING ERRCODE='23514'; END IF;
 active_now:=COALESCE(row_data->>'moderation_status',row_data->>'status')<>'archived';
 was_active:=TG_OP='UPDATE' AND COALESCE(previous->>'moderation_status',previous->>'status')<>'archived';
 SELECT EXISTS(SELECT 1 FROM jsonb_array_elements(videos) v WHERE NOT(old_videos @> jsonb_build_array(v))) INTO added;
 -- Preserve unchanged/reordered/removed historical videos, including on paid downgrades.
 IF NOT added AND (was_active OR NOT active_now OR jsonb_array_length(videos)=0) THEN RETURN NEW; END IF;
 PERFORM 1 FROM provider_organizations WHERE id=provider FOR UPDATE;
 allowance:=provider_current_benefits(provider);
 IF COALESCE((allowance->>'video_uploads_paused')::boolean,true) THEN RAISE EXCEPTION 'Your plan video uploads are temporarily paused.' USING ERRCODE='23514'; END IF;
 IF COALESCE((allowance->>'max_videos')::integer,0)=0 THEN RAISE EXCEPTION 'Your plan does not include videos yet. Videos open once our team approves your business and your plan allows them.' USING ERRCODE='23514'; END IF;
 IF jsonb_array_length(videos)>(allowance->>'max_videos')::integer THEN
  RAISE EXCEPTION 'Your plan allows at most % video(s) per post.',allowance->>'max_videos' USING ERRCODE='23514'; END IF;
 FOR item IN SELECT value FROM jsonb_array_elements(videos) LOOP
  IF NOT(old_videos @> jsonb_build_array(item)) OR NOT was_active THEN
   IF NOT EXISTS(SELECT 1 FROM provider_post_video_assets a WHERE a.provider_id=provider AND a.url=item#>>'{}'
      AND a.duration_seconds<=(allowance->>'max_video_seconds')::integer AND a.size_bytes<=(allowance->>'max_video_bytes')::bigint) THEN
    RAISE EXCEPTION 'Your plan requires verified videos within the current duration and size limits.' USING ERRCODE='23514'; END IF;
  END IF;
 END LOOP;
 IF active_now THEN
  SELECT COALESCE((SELECT sum(jsonb_array_length(COALESCE(factory_details->'video_urls','[]'::jsonb))) FROM products WHERE provider_id=provider AND id<>NEW.id AND moderation_status<>'archived'),0)
       + COALESCE((SELECT sum(jsonb_array_length(COALESCE(attributes->'video_urls','[]'::jsonb))) FROM provider_listings WHERE provider_id=provider AND id<>NEW.id AND status<>'archived'),0)
       + jsonb_array_length(videos) INTO used;
  IF used>(allowance->>'max_provider_videos')::integer THEN RAISE EXCEPTION 'Your plan allows % live videos at once. Remove or replace an old video before adding another.',allowance->>'max_provider_videos' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END;$function$;

CREATE OR REPLACE FUNCTION enforce_provider_hall_capacity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE cap int;used int;
BEGIN
 IF NEW.role<>'provider' OR NEW.state<>'active' OR NEW.provider_id IS NULL OR NOT EXISTS(SELECT 1 FROM chat_rooms WHERE id=NEW.room_id AND kind='town_hall') THEN RETURN NEW;END IF;
 IF TG_OP='UPDATE' AND OLD.provider_id=NEW.provider_id AND OLD.room_id=NEW.room_id AND OLD.role='provider' AND OLD.state='active' THEN RETURN NEW;END IF;
 PERFORM 1 FROM provider_organizations WHERE id=NEW.provider_id FOR UPDATE;
 IF EXISTS(SELECT 1 FROM chat_participants p WHERE p.room_id=NEW.room_id AND p.provider_id=NEW.provider_id AND p.role='provider' AND p.state='active') THEN RETURN NEW;END IF;
 SELECT (provider_current_benefits(provider_id)->>'town_hall_room_limit')::int INTO cap FROM provider_public_identity WHERE provider_id=NEW.provider_id AND verified AND paid_active;
 IF COALESCE(cap,0)=0 THEN RAISE EXCEPTION 'Your plan needs verified paid access to join Town Hall.' USING ERRCODE='23514';END IF;
 SELECT count(DISTINCT p.room_id) INTO used FROM chat_participants p JOIN chat_rooms r ON r.id=p.room_id JOIN town_hall_requests h ON h.room_id=r.id
 WHERE p.provider_id=NEW.provider_id AND p.role='provider' AND p.state='active' AND r.kind='town_hall' AND r.state='open' AND h.engagement_deadline>clock_timestamp();
 IF used>=cap THEN RAISE EXCEPTION 'Your plan Town Hall room limit has been reached. Leave a request before joining another.' USING ERRCODE='23514';END IF;
 RETURN NEW;
END;$$;

-- The one-time free Gold month is not spent while everything is free anyway. Months
-- already running finish normally.
CREATE OR REPLACE FUNCTION grant_provider_free_month(provider uuid) RETURNS void LANGUAGE sql AS $$
 INSERT INTO provider_subscriptions(provider_id,plan_id,status,tx_ref,customer_email,starts_at,current_period_end,
  expected_amount_ngn,billing_mode,duration_months,billing_provider)
 SELECT p.id, plan.id, 'active', 'free-month-' || p.id, u.email, now(), now() + interval '30 days',
  plan.amount_ngn, 'one_time', 1, 'free_month'
 FROM provider_organizations p JOIN users u ON u.id = p.owner_user_id
 JOIN provider_subscription_plans plan ON plan.code = 'provider-business'
 WHERE p.id = provider AND p.is_active AND p.verification_status = 'approved'
  AND NOT EXISTS (SELECT 1 FROM active_launch)
  AND NOT EXISTS (SELECT 1 FROM provider_subscriptions s WHERE s.provider_id = p.id
   AND s.status = 'active' AND s.current_period_end > now())
 ON CONFLICT (tx_ref) DO NOTHING;
$$;
