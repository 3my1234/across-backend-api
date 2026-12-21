-- Events v1 (owner decision 20 Dec 2026): verified businesses post events (parties,
-- campus events, concerts...) with a poster and, if they like, a video of up to two
-- minutes. People see what is on, tap "I'm going" (and get a reminder), heart, save,
-- share and comment. Comments on events AND adverts get a heart and a thumbs-down;
-- the thumbs-down count is never shown, it only sinks bad comments.
-- Additive only: existing adverts, comments, plans and limits are unchanged.

CREATE TABLE IF NOT EXISTS community_events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 provider_id uuid NOT NULL REFERENCES provider_organizations(id) ON DELETE CASCADE,
 created_by uuid REFERENCES users(id) ON DELETE SET NULL,
 title text NOT NULL CHECK (char_length(btrim(title)) BETWEEN 3 AND 80),
 description text NOT NULL DEFAULT '' CHECK (char_length(description) <= 1500),
 category text NOT NULL DEFAULT 'party' CHECK (category IN ('party','campus','concert','sports','faith','business','other')),
 starts_at timestamptz NOT NULL,
 ends_at timestamptz NOT NULL,
 venue text NOT NULL CHECK (char_length(btrim(venue)) BETWEEN 2 AND 120),
 city text NOT NULL CHECK (char_length(btrim(city)) BETWEEN 2 AND 60),
 region text NOT NULL DEFAULT '' CHECK (char_length(region) <= 60),
 country_code text NOT NULL DEFAULT 'NG' CHECK (country_code ~ '^[A-Z]{2}$'),
 campus text NOT NULL DEFAULT '' CHECK (char_length(campus) <= 60),
 latitude double precision CHECK (latitude BETWEEN -90 AND 90),
 longitude double precision CHECK (longitude BETWEEN -180 AND 180),
 price_ngn numeric(12,2) CHECK (price_ngn IS NULL OR price_ngn BETWEEN 0 AND 10000000),
 ticket_note text NOT NULL DEFAULT '' CHECK (char_length(ticket_note) <= 200),
 poster_url text NOT NULL CHECK (poster_url LIKE 'https://%'),
 video_url text CHECK (video_url IS NULL OR video_url LIKE 'https://%'),
 video_thumbnail_url text CHECK (video_thumbnail_url IS NULL OR video_thumbnail_url LIKE 'https://%'),
 going bigint NOT NULL DEFAULT 0 CHECK (going >= 0),
 state text NOT NULL DEFAULT 'live' CHECK (state IN ('live','cancelled','removed','hidden')),
 removed_reason text,
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK (ends_at > starts_at AND ends_at <= starts_at + interval '14 days'),
 CHECK ((latitude IS NULL) = (longitude IS NULL))
);
-- What's on: upcoming and running events, soonest first. Ended events drop out by time.
CREATE INDEX IF NOT EXISTS community_events_upcoming ON community_events(starts_at, id) WHERE state = 'live';
CREATE INDEX IF NOT EXISTS community_events_campus ON community_events(lower(campus), starts_at) WHERE state = 'live' AND campus <> '';
CREATE INDEX IF NOT EXISTS community_events_city ON community_events(lower(city), starts_at) WHERE state = 'live';
CREATE INDEX IF NOT EXISTS community_events_provider ON community_events(provider_id, created_at DESC);

-- Only an approved business can post, a few at a time, with its own processed poster
-- and (optionally) its own verified video of up to two minutes.
CREATE OR REPLACE FUNCTION enforce_community_event_rules() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE allowance jsonb; live_count int; today_count int;
BEGIN
 IF TG_OP = 'INSERT' OR NEW.poster_url IS DISTINCT FROM OLD.poster_url OR NEW.video_url IS DISTINCT FROM OLD.video_url THEN
  PERFORM 1 FROM provider_organizations WHERE id = NEW.provider_id FOR UPDATE;
  IF NOT EXISTS (SELECT 1 FROM provider_organizations WHERE id = NEW.provider_id AND verification_status = 'approved') THEN
   RAISE EXCEPTION 'Only approved businesses can post events.' USING ERRCODE = '23514';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM provider_image_assets WHERE provider_id = NEW.provider_id AND url = NEW.poster_url) THEN
   RAISE EXCEPTION 'Upload the event poster from your business account.' USING ERRCODE = '23514';
  END IF;
  IF NEW.video_url IS NOT NULL THEN
   allowance := provider_current_benefits(NEW.provider_id);
   IF NOT EXISTS (SELECT 1 FROM provider_post_video_assets a WHERE a.provider_id = NEW.provider_id AND a.url = NEW.video_url
      AND a.duration_seconds <= 120.5 AND a.size_bytes <= COALESCE((allowance->>'max_video_bytes')::bigint, 0)) THEN
    RAISE EXCEPTION 'Event videos must be uploaded from your business account and be two minutes or shorter.' USING ERRCODE = '23514';
   END IF;
  END IF;
 END IF;
 IF TG_OP = 'INSERT' THEN
  SELECT count(*) INTO live_count FROM community_events WHERE provider_id = NEW.provider_id AND state = 'live' AND ends_at > clock_timestamp();
  IF live_count >= 10 THEN
   RAISE EXCEPTION 'You can have up to 10 upcoming events at once. Remove or wait for one to end.' USING ERRCODE = '23514';
  END IF;
  SELECT count(*) INTO today_count FROM community_events WHERE provider_id = NEW.provider_id AND created_at > clock_timestamp() - interval '24 hours';
  IF today_count >= 5 THEN
   RAISE EXCEPTION 'You can post up to 5 events a day. Try again tomorrow.' USING ERRCODE = '23514';
  END IF;
  IF NEW.ends_at <= clock_timestamp() THEN
   RAISE EXCEPTION 'This event has already ended.' USING ERRCODE = '23514';
  END IF;
  IF NEW.starts_at > clock_timestamp() + interval '180 days' THEN
   RAISE EXCEPTION 'Post events up to six months ahead.' USING ERRCODE = '23514';
  END IF;
 END IF;
 NEW.updated_at := now();
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS community_event_rules ON community_events;
CREATE TRIGGER community_event_rules BEFORE INSERT OR UPDATE ON community_events FOR EACH ROW EXECUTE FUNCTION enforce_community_event_rules();

-- "I'm going": once per person, counted on the event, reminded once before it starts.
CREATE TABLE IF NOT EXISTS community_event_going (
 event_id uuid NOT NULL REFERENCES community_events(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now(),
 reminded_at timestamptz,
 PRIMARY KEY (event_id, user_id)
);
CREATE INDEX IF NOT EXISTS community_event_going_mine ON community_event_going(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS community_event_going_remind ON community_event_going(event_id) WHERE reminded_at IS NULL;

CREATE OR REPLACE FUNCTION maintain_community_event_going() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'INSERT' THEN
  UPDATE community_events SET going = going + 1 WHERE id = NEW.event_id;
 ELSE
  UPDATE community_events SET going = GREATEST(going - 1, 0) WHERE id = OLD.event_id;
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS community_event_going_count ON community_event_going;
CREATE TRIGGER community_event_going_count AFTER INSERT OR DELETE ON community_event_going FOR EACH ROW EXECUTE FUNCTION maintain_community_event_going();

-- Reports: once per person. Five different people hide the event until the team looks.
CREATE TABLE IF NOT EXISTS community_event_reports (
 event_id uuid NOT NULL REFERENCES community_events(id) ON DELETE CASCADE,
 reporter_user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 reason text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 300),
 state text NOT NULL DEFAULT 'open' CHECK (state IN ('open','resolved')),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (event_id, reporter_user_id)
);
CREATE INDEX IF NOT EXISTS community_event_reports_open ON community_event_reports(created_at) WHERE state = 'open';

-- Hearts, saves and comments already exist for adverts; events use the same tables.
ALTER TABLE advert_reactions DROP CONSTRAINT IF EXISTS advert_reactions_kind_check;
ALTER TABLE advert_reactions ADD CONSTRAINT advert_reactions_kind_check CHECK (kind IN ('product','service','event'));
ALTER TABLE advert_reaction_counts DROP CONSTRAINT IF EXISTS advert_reaction_counts_kind_check;
ALTER TABLE advert_reaction_counts ADD CONSTRAINT advert_reaction_counts_kind_check CHECK (kind IN ('product','service','event'));
ALTER TABLE advert_comments DROP CONSTRAINT IF EXISTS advert_comments_kind_check;
ALTER TABLE advert_comments ADD CONSTRAINT advert_comments_kind_check CHECK (kind IN ('product','service','event'));

-- Heart / thumbs-down on comments (adverts and events). One vote per person per
-- comment; running totals live on the comment so lists never count rows.
ALTER TABLE advert_comments ADD COLUMN IF NOT EXISTS likes bigint NOT NULL DEFAULT 0 CHECK (likes >= 0);
ALTER TABLE advert_comments ADD COLUMN IF NOT EXISTS dislikes bigint NOT NULL DEFAULT 0 CHECK (dislikes >= 0);
CREATE TABLE IF NOT EXISTS advert_comment_votes (
 comment_id uuid NOT NULL REFERENCES advert_comments(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 vote smallint NOT NULL CHECK (vote IN (1,-1)),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (comment_id, user_id)
);
CREATE OR REPLACE FUNCTION maintain_advert_comment_votes() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE up bigint := 0; down bigint := 0; target uuid;
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') THEN
  target := OLD.comment_id;
  IF OLD.vote = 1 THEN up := up - 1; ELSE down := down - 1; END IF;
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') THEN
  target := NEW.comment_id;
  IF NEW.vote = 1 THEN up := up + 1; ELSE down := down + 1; END IF;
 END IF;
 UPDATE advert_comments SET likes = GREATEST(likes + up, 0), dislikes = GREATEST(dislikes + down, 0) WHERE id = target;
 RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS advert_comment_vote_counts ON advert_comment_votes;
CREATE TRIGGER advert_comment_vote_counts AFTER INSERT OR UPDATE OF vote OR DELETE ON advert_comment_votes FOR EACH ROW EXECUTE FUNCTION maintain_advert_comment_votes();

-- Event videos may be two minutes whatever the plan allows for products and services.
-- The length is fixed when the upload starts (NULL = the plan's length, as before).
ALTER TABLE IF EXISTS provider_video_uploads ADD COLUMN IF NOT EXISTS max_seconds integer CHECK (max_seconds IS NULL OR max_seconds BETWEEN 5 AND 600);

-- Finished videos used by an event are "in use" (see videoInUse in video_storage.go).
CREATE INDEX IF NOT EXISTS community_events_video ON community_events(provider_id, video_url) WHERE video_url IS NOT NULL;
