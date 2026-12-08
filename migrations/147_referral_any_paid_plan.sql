-- Referral reward: a referred business's first real payment earns the referrer 495 XP on ANY paid plan.
-- Migration 135 still listed the old prices (500/1,000/2,000/5,000), so Silver (2,500) and Diamond (10,000)
-- payments never qualified. The amount paid is already checked against the subscription's own price,
-- so the plan price list is dropped; future price changes (Bronze to 1,500) keep working.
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
    AND plan.amount_ngn>0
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
