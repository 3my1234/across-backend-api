-- One phone = one notification entry. The app sends a stable per-app phone ID (Android ID /
-- iOS vendor ID); a new token from the same phone retires the phone's older entries.
ALTER TABLE user_push_tokens ADD COLUMN IF NOT EXISTS device_id text CHECK (device_id IS NULL OR char_length(device_id) BETWEEN 8 AND 128);
CREATE INDEX IF NOT EXISTS user_push_tokens_device ON user_push_tokens(device_id) WHERE device_id IS NOT NULL AND disabled_at IS NULL;
