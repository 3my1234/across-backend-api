-- GIF memes in chats (TikTok-style GIF button). A message keeps the GIPHY GIF's id and
-- GIPHY links (shown from GIPHY, as its terms ask), never a copy of the file.
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS gif jsonb;
ALTER TABLE provider_conversation_messages ADD COLUMN IF NOT EXISTS gif jsonb;
