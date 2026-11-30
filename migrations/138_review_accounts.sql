-- Google Play reviewer test businesses can explore every provider feature, but must
-- never reach real customers: they cannot apply to or send offers in Town Hall.
-- Listings they submit already wait for admin approval, so they stay hidden.
ALTER TABLE provider_organizations ADD COLUMN is_review_account boolean NOT NULL DEFAULT false;
UPDATE provider_organizations p SET is_review_account = true
FROM users u WHERE u.id = p.owner_user_id AND u.email LIKE 'play.review.%@atlxpres.com';
