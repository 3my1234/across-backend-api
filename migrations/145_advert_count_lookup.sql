-- Advert counts are read per listing; this lets views be summed without scanning every day of every listing.
CREATE INDEX IF NOT EXISTS discovery_metrics_listing ON discovery_daily_metrics(kind, listing_id);
