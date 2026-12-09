-- Refresh-token families: every refresh token a session has ever used is remembered, so
-- presenting ANY spent one (not only the last) is recognised as theft.
CREATE TABLE identity.spent_refresh (
  hash       bytea PRIMARY KEY CHECK (length(hash) = 32),
  session_id uuid NOT NULL REFERENCES identity.sessions (id) ON DELETE RESTRICT,
  spent_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX spent_refresh_session ON identity.spent_refresh (session_id);
-- Carry over the hash the old design kept on the session row.
INSERT INTO identity.spent_refresh (hash, session_id)
  SELECT prev_refresh_hash, id FROM identity.sessions WHERE prev_refresh_hash IS NOT NULL;
ALTER TABLE identity.sessions DROP COLUMN prev_refresh_hash;

-- A password-reset code is a third kind of challenge.
ALTER TABLE identity.challenges DROP CONSTRAINT challenges_purpose_check;
ALTER TABLE identity.challenges ADD CONSTRAINT challenges_purpose_check CHECK (purpose IN ('email','phone','reset'));

-- A session ends at an absolute age whatever the activity; the application enforces it and the
-- database refuses a refresh expiry beyond it.
-- Sessions rotated under the old, uncapped rule may sit past the cap; clamp them first.
UPDATE identity.sessions SET refresh_expires = created_at + interval '90 days' WHERE refresh_expires > created_at + interval '90 days';
ALTER TABLE identity.sessions ADD CONSTRAINT refresh_within_max_age
  CHECK (refresh_expires <= created_at + interval '90 days');
