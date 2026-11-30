-- Standard metal order: Bronze < Silver < Gold < Diamond.
-- Before this, the ₦10,000 top plan was called Gold and the ₦5,000 plan Diamond.
-- Every allowance stays with the same plan and price; only the name, badge and
-- internal tier code move. Subscriptions, payments and plan codes are untouched.

UPDATE provider_subscription_plans SET name = CASE code WHEN 'provider-business' THEN 'Gold' ELSE 'Diamond' END,
 badge_tier = CASE code WHEN 'provider-business' THEN 'gold' ELSE 'diamond' END,
 updated_at = now()
WHERE code IN ('provider-business','provider-diamond');

-- The per-tier video settings follow their plan: the old gold_* (top plan) values
-- become diamond_*, and the launch switch for the ₦5,000 plan is now gold_enabled.
ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_videos_per_listing TO swap_videos_per_listing;
ALTER TABLE provider_video_launch_policy RENAME COLUMN gold_videos_per_listing TO diamond_videos_per_listing;
ALTER TABLE provider_video_launch_policy RENAME COLUMN swap_videos_per_listing TO gold_videos_per_listing;
ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_provider_videos TO swap_provider_videos;
ALTER TABLE provider_video_launch_policy RENAME COLUMN gold_provider_videos TO diamond_provider_videos;
ALTER TABLE provider_video_launch_policy RENAME COLUMN swap_provider_videos TO gold_provider_videos;
ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_max_seconds TO swap_max_seconds;
ALTER TABLE provider_video_launch_policy RENAME COLUMN gold_max_seconds TO diamond_max_seconds;
ALTER TABLE provider_video_launch_policy RENAME COLUMN swap_max_seconds TO gold_max_seconds;
ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_watch_minutes TO swap_watch_minutes;
ALTER TABLE provider_video_launch_policy RENAME COLUMN gold_watch_minutes TO diamond_watch_minutes;
ALTER TABLE provider_video_launch_policy RENAME COLUMN swap_watch_minutes TO gold_watch_minutes;
ALTER TABLE provider_video_launch_policy RENAME COLUMN diamond_enabled TO gold_enabled;

-- Same functions as before with the two tier codes exchanged.
CREATE OR REPLACE FUNCTION public.enforce_provider_listing_capacity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE cap integer; used integer; provider uuid; tier text; max_images integer; max_videos integer; images jsonb; videos jsonb; item jsonb; previous jsonb; row_data jsonb;
BEGIN
 provider:=NEW.provider_id;IF provider IS NULL THEN RETURN NEW;END IF;
 IF TG_OP='UPDATE' AND NEW.provider_id IS DISTINCT FROM OLD.provider_id THEN RAISE EXCEPTION 'Your plan listing owner cannot be changed.' USING ERRCODE='23514';END IF;
 PERFORM 1 FROM provider_organizations WHERE id=provider FOR UPDATE;
 SELECT badge_tier INTO tier FROM provider_public_identity WHERE provider_id=provider;
 cap:=(provider_current_benefits(provider)->>'post_limit')::int;
 IF cap IS NULL THEN RAISE EXCEPTION 'Provider profile is required';END IF;
 row_data:=to_jsonb(NEW);previous:=CASE WHEN TG_OP='UPDATE' THEN to_jsonb(OLD) ELSE '{}'::jsonb END;
 IF TG_OP='INSERT' OR (COALESCE(previous->>'status',previous->>'moderation_status')='archived' AND COALESCE(row_data->>'status',row_data->>'moderation_status')<>'archived') THEN
  SELECT (SELECT count(*) FROM products WHERE provider_id=provider AND moderation_status<>'archived' AND id<>NEW.id)+(SELECT count(*) FROM provider_listings WHERE provider_id=provider AND status<>'archived' AND id<>NEW.id) INTO used;
  IF used>=cap THEN RAISE EXCEPTION 'Your plan post limit has been reached. Products and services share one limit. Archive a post or upgrade.' USING ERRCODE='23514';END IF;
 END IF;
 max_images:=(provider_tier_benefits(tier)->>'max_images')::int;
 max_videos:=(provider_tier_benefits(tier)->>'max_videos')::int;
 images:=COALESCE(row_data->'image_urls',row_data->'media_urls','[]'::jsonb);
 videos:=COALESCE(row_data#>'{attributes,video_urls}',row_data#>'{factory_details,video_urls}','[]'::jsonb);
 -- Preserve existing records. New media or resubmission must meet today's plan.
 IF TG_OP='INSERT' OR row_data->'image_urls' IS DISTINCT FROM previous->'image_urls' OR row_data->'media_urls' IS DISTINCT FROM previous->'media_urls' OR row_data#>'{attributes,video_urls}' IS DISTINCT FROM previous#>'{attributes,video_urls}' OR row_data#>'{factory_details,video_urls}' IS DISTINCT FROM previous#>'{factory_details,video_urls}' THEN
  IF jsonb_typeof(images)<>'array' OR (jsonb_array_length(images)>max_images AND (TG_OP='INSERT' OR NOT(images <@ COALESCE(previous->'image_urls',previous->'media_urls','[]'::jsonb)) OR jsonb_array_length(images)>jsonb_array_length(COALESCE(previous->'image_urls',previous->'media_urls','[]'::jsonb)))) THEN RAISE EXCEPTION 'Your plan allows at most % image(s) per post. Upgrade for more images.',max_images USING ERRCODE='23514';END IF;
  IF jsonb_typeof(videos)<>'array' OR (jsonb_array_length(videos)>max_videos AND (TG_OP='INSERT' OR NOT(videos <@ COALESCE(previous#>'{attributes,video_urls}',previous#>'{factory_details,video_urls}','[]'::jsonb)) OR jsonb_array_length(videos)>jsonb_array_length(COALESCE(previous#>'{attributes,video_urls}',previous#>'{factory_details,video_urls}','[]'::jsonb)))) THEN RAISE EXCEPTION 'Your plan allows at most % video(s) per post. Upgrade to Gold or Diamond for new videos.',max_videos USING ERRCODE='23514';END IF;
  FOR item IN SELECT value FROM jsonb_array_elements(videos) WHERE NOT(COALESCE(previous#>'{attributes,video_urls}','[]'::jsonb) @> jsonb_build_array(value) OR COALESCE(previous#>'{factory_details,video_urls}','[]'::jsonb) @> jsonb_build_array(value)) OR TG_OP='INSERT' LOOP
   IF NOT EXISTS(SELECT 1 FROM provider_post_video_assets a WHERE a.provider_id=provider AND a.url=item#>>'{}' AND a.duration_seconds<=(provider_current_benefits(provider)->>'max_video_seconds')::int) THEN RAISE EXCEPTION 'Your plan requires verified videos within your current duration allowance. Upload the video again.' USING ERRCODE='23514';END IF;
  END LOOP;
 END IF;
 IF TG_OP='UPDATE' AND previous->>'published_at' IS NULL AND COALESCE(row_data->>'status',row_data->>'moderation_status') IN('pending','approved') AND COALESCE(row_data->>'status',row_data->>'moderation_status') IS DISTINCT FROM COALESCE(previous->>'status',previous->>'moderation_status') THEN
  SELECT (SELECT count(*) FROM products WHERE provider_id=provider AND moderation_status<>'archived' AND id<>NEW.id)+(SELECT count(*) FROM provider_listings WHERE provider_id=provider AND status<>'archived' AND id<>NEW.id)+1 INTO used;
  IF used>cap THEN RAISE EXCEPTION 'Your plan listing limit is exceeded. Archive listings or upgrade before publishing another listing.' USING ERRCODE='23514';END IF;
 END IF;
 RETURN NEW;
END;$function$
;
CREATE OR REPLACE FUNCTION public.enforce_provider_video_launch_policy()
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
 IF COALESCE((allowance->>'max_videos')::integer,0)=0 OR jsonb_array_length(videos)>(allowance->>'max_videos')::integer THEN
  RAISE EXCEPTION 'Your plan permits new videos on Diamond only, one per listing.' USING ERRCODE='23514'; END IF;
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
  IF used>(allowance->>'max_provider_videos')::integer THEN RAISE EXCEPTION 'Your plan provider-wide active video allowance is full. Remove a video before adding another.' USING ERRCODE='23514'; END IF;
 END IF;
 RETURN NEW;
END;$function$
;
CREATE OR REPLACE FUNCTION public.provider_active_job_limit()
 RETURNS integer
 LANGUAGE sql
 IMMUTABLE
AS $function$ SELECT 1 $function$
;
CREATE OR REPLACE FUNCTION public.provider_active_job_limit(provider uuid)
 RETURNS integer
 LANGUAGE sql
 STABLE
AS $function$
 SELECT CASE COALESCE((SELECT badge_tier FROM provider_public_identity WHERE provider_id=provider),'') WHEN 'gold' THEN 5 WHEN 'diamond' THEN 10 ELSE 1 END;
$function$
;
CREATE OR REPLACE FUNCTION public.provider_tier_benefits(tier text)
 RETURNS jsonb
 LANGUAGE sql
 STABLE
AS $function$
SELECT jsonb_build_object('post_limit',CASE tier WHEN 'bronze' THEN 3 WHEN 'silver' THEN 10 WHEN 'gold' THEN 25 WHEN 'diamond' THEN 60 ELSE 1 END,
 'max_images',CASE tier WHEN 'bronze' THEN 3 WHEN 'silver' THEN 5 WHEN 'gold' THEN 8 WHEN 'diamond' THEN 12 ELSE 1 END,
 'max_videos',CASE WHEN tier='diamond' THEN policy.diamond_videos_per_listing WHEN tier='gold' AND policy.gold_enabled THEN policy.gold_videos_per_listing ELSE 0 END,
 'max_video_seconds',CASE tier WHEN 'diamond' THEN policy.diamond_max_seconds WHEN 'gold' THEN policy.gold_max_seconds ELSE LEAST(policy.max_seconds,180) END,
 'max_provider_videos',CASE tier WHEN 'diamond' THEN policy.diamond_provider_videos WHEN 'gold' THEN policy.gold_provider_videos ELSE policy.videos_per_provider END,
 'video_watch_minutes',CASE tier WHEN 'diamond' THEN policy.diamond_watch_minutes WHEN 'gold' THEN policy.gold_watch_minutes ELSE 0 END,
 'max_video_bytes',policy.max_upload_bytes,'video_uploads_paused',policy.uploads_paused,
 'town_hall',tier IN('bronze','silver','gold','diamond'),
 'town_hall_room_limit',CASE tier WHEN 'bronze' THEN 3 WHEN 'silver' THEN 5 WHEN 'gold' THEN 8 WHEN 'diamond' THEN 10 ELSE 0 END,
 'promotional_weight',CASE tier WHEN 'silver' THEN 2 WHEN 'gold' THEN 3 WHEN 'diamond' THEN 5 ELSE 1 END,
 'visibility',CASE tier WHEN 'bronze' THEN 'basic' WHEN 'silver' THEN 'standard' WHEN 'gold' THEN 'enhanced' WHEN 'diamond' THEN 'premium' ELSE 'limited' END,
 'combined_limit',true,'direct_messaging',true,'recommended',true,'town_hall_search',tier IN('bronze','silver','gold','diamond')) FROM provider_video_launch_policy policy WHERE singleton;
$function$
;
CREATE OR REPLACE FUNCTION public.reconcile_referral_reward(referred uuid)
 RETURNS void
 LANGUAGE plpgsql
AS $function$
DECLARE referral user_referrals%ROWTYPE; eligible BOOLEAN; awarded INTEGER;
BEGIN
 IF NOT EXISTS(SELECT 1 FROM referral_program_settings WHERE id AND enabled) THEN RETURN; END IF;
 SELECT * INTO referral FROM user_referrals WHERE referred_user_id=referred FOR UPDATE;
 IF NOT FOUND THEN RETURN; END IF;
 SELECT EXISTS(SELECT 1 FROM users a JOIN users b ON b.id=referral.referrer_user_id
               WHERE a.id=referred AND a.email_verified AND a.is_active AND b.email_verified AND b.is_active) INTO eligible;
 IF NOT eligible THEN RETURN; END IF;
 IF referral.signup_awarded_at IS NULL THEN
  INSERT INTO xp_transactions(user_id,amount,reason,reference_id)
   VALUES(referral.referrer_user_id,5,'referral_signup',referred::text) ON CONFLICT DO NOTHING;
  GET DIAGNOSTICS awarded=ROW_COUNT;
  IF awarded=1 THEN
   INSERT INTO notifications(user_id,type,title,body,data,event_key)
    VALUES(referral.referrer_user_id,'xp_earned','Referral signup reward','You earned 5 XP for a verified new account.',
           jsonb_build_object('xp',5,'reason','referral_signup'),'referral-signup:'||referred::text) ON CONFLICT DO NOTHING;
  END IF;
  UPDATE user_referrals SET signup_awarded_at=now() WHERE referred_user_id=referred;
 END IF;
 IF referral.provider_awarded_at IS NULL THEN
  SELECT EXISTS(
   SELECT 1 FROM provider_organizations org
   JOIN provider_subscriptions sub ON sub.provider_id=org.id
   JOIN provider_subscription_plans plan ON plan.id=sub.plan_id
   JOIN provider_subscription_payments pay ON pay.subscription_id=sub.id
   WHERE org.owner_user_id=referred AND pay.currency_code='NGN' AND pay.amount>0 AND NOT pay.test_purchase AND pay.referral_eligible
    AND sub.expected_amount_ngn>0 AND pay.amount+0.01>=sub.expected_amount_ngn
    AND plan.code IN ('provider-monthly','provider-growth','provider-business','provider-diamond')
    AND plan.amount_ngn IN (500,1000,2000,5000)
  ) INTO eligible;
  IF eligible THEN
   INSERT INTO xp_transactions(user_id,amount,reason,reference_id)
    VALUES(referral.referrer_user_id,495,'referral_provider',referred::text) ON CONFLICT DO NOTHING;
   GET DIAGNOSTICS awarded=ROW_COUNT;
   IF awarded=1 THEN
    INSERT INTO notifications(user_id,type,title,body,data,event_key)
     VALUES(referral.referrer_user_id,'xp_earned','Provider referral reward','A referred provider made their first qualifying payment. You earned another 495 XP: 500 XP total for this referral.',
            jsonb_build_object('xp',495,'reason','referral_provider'),'referral-provider:'||referred::text) ON CONFLICT DO NOTHING;
   END IF;
   UPDATE user_referrals SET provider_awarded_at=now() WHERE referred_user_id=referred;
  END IF;
 END IF;
END $function$
;

