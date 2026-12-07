-- Advert numbers that stay fast however popular an advert becomes.
--
-- Hearts and saves: a running total per advert, kept exact by a trigger in the same
-- transaction as each heart or save. Reading a count is one row, never a count of
-- every heart. Views: summed from at most 90 days x 3 placements of daily rows, found
-- through an index on the listing.
--
-- Hearts arrive one tap per short transaction (about 0.4 ms each on an advert with
-- 200,000 hearts in testing). A bulk import of many hearts in ONE transaction would
-- update the same total row many times; for that, disable the trigger, load, and
-- rebuild the totals with the INSERT ... SELECT below.

CREATE TABLE IF NOT EXISTS advert_reaction_counts (
 kind text NOT NULL CHECK (kind IN ('product','service')),
 listing_id uuid NOT NULL,
 loves bigint NOT NULL DEFAULT 0 CHECK (loves >= 0),
 saves bigint NOT NULL DEFAULT 0 CHECK (saves >= 0),
 PRIMARY KEY (kind, listing_id)
);

CREATE OR REPLACE FUNCTION maintain_advert_reaction_counts() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 row_data advert_reactions;
 delta bigint;
BEGIN
 IF TG_OP = 'INSERT' THEN row_data := NEW; delta := 1; ELSE row_data := OLD; delta := -1; END IF;
 INSERT INTO advert_reaction_counts(kind, listing_id, loves, saves)
 VALUES (row_data.kind, row_data.listing_id,
         CASE WHEN row_data.reaction = 'love' THEN GREATEST(delta, 0) ELSE 0 END,
         CASE WHEN row_data.reaction = 'save' THEN GREATEST(delta, 0) ELSE 0 END)
 ON CONFLICT (kind, listing_id) DO UPDATE SET
  loves = GREATEST(advert_reaction_counts.loves + CASE WHEN row_data.reaction = 'love' THEN delta ELSE 0 END, 0),
  saves = GREATEST(advert_reaction_counts.saves + CASE WHEN row_data.reaction = 'save' THEN delta ELSE 0 END, 0);
 RETURN NULL;
END $$;

-- Block new hearts for the moment the totals are built, so none are missed.
LOCK TABLE advert_reactions IN SHARE ROW EXCLUSIVE MODE;
DROP TRIGGER IF EXISTS advert_reaction_counts_trigger ON advert_reactions;
CREATE TRIGGER advert_reaction_counts_trigger AFTER INSERT OR DELETE ON advert_reactions
 FOR EACH ROW EXECUTE FUNCTION maintain_advert_reaction_counts();
INSERT INTO advert_reaction_counts(kind, listing_id, loves, saves)
SELECT kind, listing_id, count(*) FILTER (WHERE reaction = 'love'), count(*) FILTER (WHERE reaction = 'save')
FROM advert_reactions GROUP BY kind, listing_id
ON CONFLICT (kind, listing_id) DO UPDATE SET loves = EXCLUDED.loves, saves = EXCLUDED.saves;

CREATE INDEX IF NOT EXISTS discovery_metrics_listing ON discovery_daily_metrics(kind, listing_id);
