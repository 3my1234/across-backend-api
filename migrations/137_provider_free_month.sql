-- Every provider gets one free month of Gold, once. It starts when our team approves
-- the business (and today for approved businesses that are not paying). It is a
-- subscription row with billing_provider 'free_month': no payment row is ever made,
-- so revenue, referral rewards and finance reports do not count it. When the 30 days
-- end the provider is on the Free plan; nothing is charged automatically.
ALTER TABLE provider_subscriptions DROP CONSTRAINT provider_subscriptions_billing_provider_check;
ALTER TABLE provider_subscriptions ADD CONSTRAINT provider_subscriptions_billing_provider_check
 CHECK (billing_provider IN ('flutterwave','google_play','free_month'));

-- tx_ref 'free-month-<provider>' is unique, so a provider can only ever get one.
CREATE FUNCTION grant_provider_free_month(provider uuid) RETURNS void LANGUAGE sql AS $$
 INSERT INTO provider_subscriptions(provider_id,plan_id,status,tx_ref,customer_email,starts_at,current_period_end,
  expected_amount_ngn,billing_mode,duration_months,billing_provider)
 SELECT p.id, plan.id, 'active', 'free-month-' || p.id, u.email, now(), now() + interval '30 days',
  plan.amount_ngn, 'one_time', 1, 'free_month'
 FROM provider_organizations p JOIN users u ON u.id = p.owner_user_id
 JOIN provider_subscription_plans plan ON plan.code = 'provider-business'
 WHERE p.id = provider AND p.is_active AND p.verification_status = 'approved'
  AND NOT EXISTS (SELECT 1 FROM provider_subscriptions s WHERE s.provider_id = p.id
   AND s.status = 'active' AND s.current_period_end > now())
 ON CONFLICT (tx_ref) DO NOTHING;
$$;

CREATE FUNCTION provider_free_month_on_approval() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.verification_status = 'approved' AND (TG_OP = 'INSERT' OR OLD.verification_status IS DISTINCT FROM 'approved') THEN
  PERFORM grant_provider_free_month(NEW.id);
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER provider_free_month AFTER INSERT OR UPDATE OF verification_status ON provider_organizations
 FOR EACH ROW EXECUTE FUNCTION provider_free_month_on_approval();

-- Approved businesses that are not paying today start their month now.
SELECT grant_provider_free_month(id) FROM provider_organizations WHERE is_active AND verification_status = 'approved';

-- Customer-facing identity: a paid plan wins; otherwise an active free month counts
-- as Gold. Everything else is unchanged from migration 134.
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
 AND (sub.billing_provider='free_month' OR EXISTS(SELECT 1 FROM provider_subscription_payments pay WHERE pay.subscription_id=sub.id AND pay.currency_code='NGN' AND pay.amount>0))
 ORDER BY sub.billing_provider='free_month',sub.current_period_end DESC,sub.created_at DESC,sub.id DESC LIMIT 1
) s ON true;
