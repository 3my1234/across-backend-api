-- Hearts and saves on adverts, once per person per listing. Additive only.
CREATE TABLE IF NOT EXISTS advert_reactions (
 kind text NOT NULL CHECK (kind IN ('product','service')),
 listing_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 reaction text NOT NULL CHECK (reaction IN ('love','save')),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (kind, listing_id, reaction, user_id)
);
CREATE INDEX IF NOT EXISTS advert_reactions_by_user ON advert_reactions(user_id, reaction, created_at DESC);
