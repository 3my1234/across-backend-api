-- People who really watched an advert: 30% of the video or 10 seconds (2 seconds for a
-- photo). Counted once per person, listing and day by the existing event de-duplication.
ALTER TABLE discovery_daily_metrics ADD COLUMN views bigint NOT NULL DEFAULT 0;
