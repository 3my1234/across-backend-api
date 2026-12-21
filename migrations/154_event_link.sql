-- Events: an optional organiser link (official site, tickets, RSVP). https only; the app shows
-- the site's name and asks before leaving ATL Xpres.
ALTER TABLE community_events ADD COLUMN IF NOT EXISTS link_url text
  CHECK (link_url IS NULL OR (link_url LIKE 'https://%' AND char_length(link_url) <= 300));
