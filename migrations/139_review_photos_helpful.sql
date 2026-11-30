-- Service reviews can carry photos like product reviews (up to 4, the reviewer's own
-- uploads), and anyone signed in can mark a review "Helpful" once. Additive only.
ALTER TABLE provider_listing_reviews ADD COLUMN media_urls text[] NOT NULL DEFAULT '{}';

CREATE TABLE review_helpful_votes (
 review_kind text NOT NULL CHECK (review_kind IN ('product','service')),
 review_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (review_kind, review_id, user_id)
);
CREATE INDEX review_helpful_votes_by_user ON review_helpful_votes(user_id, review_kind);
