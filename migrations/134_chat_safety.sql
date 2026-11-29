-- Chat safety: reports about a person, an automatic hold once three different people
-- report the same account, and a log of AI message checks (results only, never the
-- chat text). Additive: no existing account, listing, plan or payment is changed.

-- A report names the person, not just the chat. It only "counts" towards a hold when
-- the reported person had actually written in that chat: a competitor cannot open a
-- chat and report a business that never replied.
CREATE TABLE user_reports (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 reporter_user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 reported_user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 source text NOT NULL CHECK (source IN ('marketplace','chat')),
 conversation_id uuid NOT NULL,
 message_id uuid,
 reason text NOT NULL CHECK (char_length(reason) BETWEEN 3 AND 1000),
 counts boolean NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 CHECK (reporter_user_id <> reported_user_id)
);
CREATE UNIQUE INDEX user_reports_once ON user_reports(reporter_user_id, reported_user_id, source, conversation_id);
CREATE INDEX user_reports_reported ON user_reports(reported_user_id, created_at DESC);

-- A held account can still sign in, read its chats and contact Support, but it cannot
-- send, post or edit, and its business is hidden from customers until the team clears it.
-- Paid plans keep running; nothing about billing is touched.
CREATE TABLE user_safety_holds (
 user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
 reason text NOT NULL,
 reporters integer NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 cleared_at timestamptz,
 cleared_by uuid,
 cleared_note text NOT NULL DEFAULT ''
);
CREATE INDEX user_safety_holds_open ON user_safety_holds(created_at DESC) WHERE cleared_at IS NULL;

-- Three different people within 30 days. Reports made before the team last cleared the
-- account do not count again.
CREATE FUNCTION apply_safety_hold() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE since timestamptz; people integer;
BEGIN
 IF NOT NEW.counts THEN RETURN NEW; END IF;
 SELECT GREATEST(now() - interval '30 days', COALESCE(max(cleared_at), '-infinity'::timestamptz)) INTO since
  FROM user_safety_holds WHERE user_id = NEW.reported_user_id;
 SELECT count(DISTINCT reporter_user_id) INTO people FROM user_reports
  WHERE reported_user_id = NEW.reported_user_id AND counts AND created_at >= since;
 IF people >= 3 THEN
  INSERT INTO user_safety_holds(user_id, reason, reporters)
  VALUES (NEW.reported_user_id, 'Reported by ' || people || ' different people in 30 days', people)
  ON CONFLICT (user_id) DO UPDATE SET reason = EXCLUDED.reason, reporters = EXCLUDED.reporters,
   created_at = CASE WHEN user_safety_holds.cleared_at IS NULL THEN user_safety_holds.created_at ELSE now() END,
   cleared_at = NULL, cleared_by = NULL, cleared_note = '';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER user_reports_hold AFTER INSERT ON user_reports FOR EACH ROW EXECUTE FUNCTION apply_safety_hold();

-- One row per person per checked message; the chat text itself is not stored.
CREATE TABLE safety_checks (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 source text NOT NULL CHECK (source IN ('marketplace','chat')),
 message_id uuid NOT NULL,
 result jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (user_id, source, message_id)
);
CREATE INDEX safety_checks_daily ON safety_checks(user_id, created_at DESC);
CREATE INDEX safety_checks_recent ON safety_checks(created_at DESC);

-- A held owner's business disappears from customer views ("verified" is what every
-- customer-facing query joins on). Badge tier and plan limits are left as they are.
CREATE OR REPLACE VIEW provider_public_identity AS
SELECT p.id provider_id,p.business_name name,COALESCE(NULLIF(p.logo_url,''),(SELECT u.avatar_url FROM users u WHERE u.id=p.owner_user_id),'') avatar_url,
 (p.is_active AND p.verification_status='approved' AND NOT EXISTS(SELECT 1 FROM user_safety_holds h WHERE h.user_id=p.owner_user_id AND h.cleared_at IS NULL)) verified,COALESCE(s.paid_active,false) paid_active,
 CASE WHEN p.is_active AND p.verification_status='approved' THEN COALESCE(s.badge_tier,'') ELSE '' END badge_tier,
 CASE WHEN s.paid_active THEN GREATEST(s.listing_limit,COALESCE((SELECT max(slot) FROM (
 SELECT plan_slot slot FROM products WHERE provider_id=p.id AND moderation_status='approved' AND published_at IS NOT NULL
 UNION ALL SELECT plan_slot FROM provider_listings WHERE provider_id=p.id AND status='approved' AND published_at IS NOT NULL) existing),1)) ELSE 1 END::int listing_limit
FROM provider_organizations p LEFT JOIN LATERAL (
 SELECT true paid_active,plan.badge_tier,plan.listing_limit FROM provider_subscriptions sub JOIN provider_subscription_plans plan ON plan.id=sub.plan_id
 WHERE sub.provider_id=p.id AND sub.status='active' AND sub.current_period_end>now() AND(sub.starts_at IS NULL OR sub.starts_at<=now())
 AND EXISTS(SELECT 1 FROM provider_subscription_payments pay WHERE pay.subscription_id=sub.id AND pay.currency_code='NGN' AND pay.amount>0)
 ORDER BY sub.current_period_end DESC,sub.created_at DESC,sub.id DESC LIMIT 1
) s ON true;
