-- First-time guides a person has already seen, so a guide is shown once per account
-- even after reinstalling the app or signing in on a new phone. Additive only.
CREATE TABLE IF NOT EXISTS product_tour_views (
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 kind text NOT NULL CHECK (kind IN ('customer','provider','chats','townhall-customer','townhall-provider')),
 seen_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (user_id, kind)
);
