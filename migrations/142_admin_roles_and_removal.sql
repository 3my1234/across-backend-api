-- Narrow staff roles (provider verification, listing review, safety) and real removal of
-- an admin. A removed admin keeps their row so history (who approved what) stays intact,
-- but the sign-in is erased: email freed, password unusable, no role access.
ALTER TABLE admins DROP CONSTRAINT IF EXISTS admins_role_check;
ALTER TABLE admins ADD CONSTRAINT admins_role_check CHECK(role IN
 ('super_admin','catalog_admin','support_admin','moderation_admin','verification_admin','listings_admin','safety_admin','finance_admin','ads_admin'));
ALTER TABLE admins ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE admin_access_events DROP CONSTRAINT IF EXISTS admin_access_events_action_check;
ALTER TABLE admin_access_events ADD CONSTRAINT admin_access_events_action_check CHECK(action IN ('created','access_updated','password_reset','deleted'));
