package controllers

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// maxPushTokensPerPlatform is how many recently seen phones of one kind an account
// keeps alerts for. It covers a spare phone or tablet while stopping reinstalls
// from piling up entries that each receive every alert.
const maxPushTokensPerPlatform = 3

// retireStalePushTokens runs after a phone registers. A build from an earlier Expo
// project gets a different token on the same phone, and that token keeps delivering,
// so the phone showed each alert twice. When the registering app names its project,
// the account's other-project (and project-less) tokens on that platform are retired,
// and only the most recently seen few per platform stay active. Retiring only sets
// disabled_at, so a retired phone comes back the next time its app registers. Alerts still
// waiting for a retired phone are closed, so they do not sit in the push queue forever
// (the same alerts go to the account's current phone).
func retireStalePushTokens(ctx context.Context, tx pgx.Tx, user, current, platform string, project *string) error {
	_, err := tx.Exec(ctx, `WITH keep AS (
 SELECT id FROM user_push_tokens
 WHERE user_id=$1::uuid AND platform=$3 AND disabled_at IS NULL
   AND ($4::uuid IS NULL OR expo_project_id=$4::uuid)
 ORDER BY id=$2::uuid DESC,last_seen_at DESC,id LIMIT $5),
retired AS (UPDATE user_push_tokens SET disabled_at=now(),updated_at=now()
 WHERE user_id=$1::uuid AND platform=$3 AND disabled_at IS NULL AND id NOT IN(SELECT id FROM keep) RETURNING id)
UPDATE notification_push_deliveries SET status='failed',last_error='phone entry retired (newer registration)',updated_at=now()
WHERE push_token_id IN(SELECT id FROM retired) AND status IN('pending','retry')`,
		user, current, platform, project, maxPushTokensPerPlatform)
	return err
}

// retireSamePhonePushTokens: one phone = one entry. A phone that registers a new token (new
// Expo project, reinstall, another account signed in) retires that phone's older entries,
// whichever account they belong to, so it never shows an alert twice or another account's alerts.
func retireSamePhonePushTokens(ctx context.Context, tx pgx.Tx, current string, device *string) error {
	if device == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `WITH retired AS (UPDATE user_push_tokens SET disabled_at=now(),updated_at=now()
 WHERE device_id=$2 AND id<>$1::uuid AND disabled_at IS NULL RETURNING id)
UPDATE notification_push_deliveries SET status='failed',last_error='phone entry retired (same phone registered again)',updated_at=now()
WHERE push_token_id IN(SELECT id FROM retired) AND status IN('pending','retry')`, current, *device)
	return err
}
