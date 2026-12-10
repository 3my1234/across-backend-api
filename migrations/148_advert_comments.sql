-- Comments on adverts, like TikTok: comments on the advert, and replies under each
-- comment (one level; a reply to a reply stays under the same comment and names who
-- it answers). Built to stay fast however busy an advert gets:
--  * the comment count lives in advert_reaction_counts (one row per advert, kept
--    exact by a trigger), and each comment keeps its own reply count, so no screen
--    ever counts rows;
--  * every list is read by index in pages (newest comments first, replies oldest
--    first), never "all comments";
--  * removed comments stay as rows (state='removed') so reports keep their evidence.

CREATE TABLE IF NOT EXISTS advert_comments (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK (kind IN ('product','service')),
 listing_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 parent_id uuid REFERENCES advert_comments(id) ON DELETE CASCADE,
 reply_to_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
 body text NOT NULL CHECK (char_length(btrim(body)) BETWEEN 1 AND 500),
 replies bigint NOT NULL DEFAULT 0 CHECK (replies >= 0),
 state text NOT NULL DEFAULT 'visible' CHECK (state IN ('visible','removed')),
 removed_reason text,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS advert_comments_page ON advert_comments(kind, listing_id, created_at DESC, id DESC)
 WHERE parent_id IS NULL AND state = 'visible';
CREATE INDEX IF NOT EXISTS advert_comments_replies ON advert_comments(parent_id, created_at, id)
 WHERE state = 'visible';
CREATE INDEX IF NOT EXISTS advert_comments_by_user ON advert_comments(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS advert_comment_reports (
 comment_id uuid NOT NULL REFERENCES advert_comments(id) ON DELETE CASCADE,
 reporter_user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 reason text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 300),
 state text NOT NULL DEFAULT 'open' CHECK (state IN ('open','resolved')),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (comment_id, reporter_user_id)
);
CREATE INDEX IF NOT EXISTS advert_comment_reports_open ON advert_comment_reports(created_at) WHERE state = 'open';

ALTER TABLE advert_reaction_counts ADD COLUMN IF NOT EXISTS comments bigint NOT NULL DEFAULT 0 CHECK (comments >= 0);

-- A comment counts while it is visible. Adding, removing or deleting one moves the
-- advert's total and (for a reply) its comment's reply count, in the same transaction.
CREATE OR REPLACE FUNCTION maintain_advert_comment_counts() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 row_data advert_comments;
 delta bigint := 0;
BEGIN
 IF TG_OP = 'INSERT' THEN
  row_data := NEW; IF NEW.state = 'visible' THEN delta := 1; END IF;
 ELSIF TG_OP = 'DELETE' THEN
  row_data := OLD; IF OLD.state = 'visible' THEN delta := -1; END IF;
 ELSE
  row_data := NEW;
  IF OLD.state = 'visible' AND NEW.state <> 'visible' THEN delta := -1;
  ELSIF OLD.state <> 'visible' AND NEW.state = 'visible' THEN delta := 1; END IF;
 END IF;
 IF delta = 0 THEN RETURN NULL; END IF;
 INSERT INTO advert_reaction_counts(kind, listing_id, comments)
 VALUES (row_data.kind, row_data.listing_id, GREATEST(delta, 0))
 ON CONFLICT (kind, listing_id) DO UPDATE SET comments = GREATEST(advert_reaction_counts.comments + delta, 0);
 IF row_data.parent_id IS NOT NULL THEN
  UPDATE advert_comments SET replies = GREATEST(replies + delta, 0) WHERE id = row_data.parent_id;
 END IF;
 RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS advert_comment_counts_trigger ON advert_comments;
CREATE TRIGGER advert_comment_counts_trigger AFTER INSERT OR DELETE OR UPDATE OF state ON advert_comments
 FOR EACH ROW EXECUTE FUNCTION maintain_advert_comment_counts();
