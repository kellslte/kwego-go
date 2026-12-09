-- Identity: parties, credentials, verification challenges and sessions.
CREATE SCHEMA identity;

CREATE TABLE identity.parties (
  id                uuid PRIMARY KEY,
  email             text NOT NULL CHECK (email = lower(btrim(email)) AND length(email) BETWEEN 3 AND 254),
  email_verified_at timestamptz,
  phone             text CHECK (phone ~ '^\+[1-9][0-9]{7,14}$'),
  phone_verified_at timestamptz,
  roles             text[] NOT NULL CHECK (cardinality(roles) >= 1 AND roles <@ ARRAY['customer','agent','merchant']),
  status            text NOT NULL CHECK (status IN ('pending','active','suspended','closed')),
  created_at        timestamptz NOT NULL,
  version           bigint NOT NULL DEFAULT 0,
  -- An account only runs once its email is verified; a number is verified only if present.
  CONSTRAINT active_needs_email CHECK (status <> 'active' OR email_verified_at IS NOT NULL),
  CONSTRAINT phone_verified_needs_phone CHECK (phone_verified_at IS NULL OR phone IS NOT NULL)
);
CREATE UNIQUE INDEX parties_email ON identity.parties (email);
-- One verified owner per phone number.
CREATE UNIQUE INDEX parties_verified_phone ON identity.parties (phone) WHERE phone_verified_at IS NOT NULL;

-- Id, email, role set and creation time never change through this table; closed is terminal.
CREATE FUNCTION identity.guard_party() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'parties are never deleted (close them)'; END IF;
  IF NEW.id <> OLD.id OR NEW.email <> OLD.email OR NEW.created_at <> OLD.created_at OR NEW.roles IS DISTINCT FROM OLD.roles THEN
    RAISE EXCEPTION 'party identity fields and roles are immutable here (role grants go through an approved step)';
  END IF;
  IF OLD.status = 'closed' AND NEW.status <> 'closed' THEN RAISE EXCEPTION 'a closed party stays closed'; END IF;
  IF OLD.email_verified_at IS NOT NULL AND NEW.email_verified_at IS DISTINCT FROM OLD.email_verified_at THEN
    RAISE EXCEPTION 'email verification is write-once';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER parties_guard BEFORE UPDATE OR DELETE ON identity.parties
  FOR EACH ROW EXECUTE FUNCTION identity.guard_party();
CREATE TRIGGER parties_no_truncate BEFORE TRUNCATE ON identity.parties
  FOR EACH STATEMENT EXECUTE FUNCTION identity.guard_party();

CREATE TABLE identity.credentials (
  party_id     uuid PRIMARY KEY REFERENCES identity.parties (id) ON DELETE RESTRICT,
  hash         text NOT NULL CHECK (hash LIKE '$argon2id$%'),
  failed       int  NOT NULL DEFAULT 0 CHECK (failed >= 0),
  locked_until timestamptz,
  version      bigint NOT NULL DEFAULT 0
);

-- One live challenge per party and purpose: a new code replaces the old one.
CREATE TABLE identity.challenges (
  id         uuid PRIMARY KEY,
  party_id   uuid NOT NULL REFERENCES identity.parties (id) ON DELETE RESTRICT,
  purpose    text NOT NULL CHECK (purpose IN ('email','phone')),
  target     text NOT NULL,
  code_hash  bytea NOT NULL CHECK (length(code_hash) = 32),
  expires_at timestamptz NOT NULL,
  attempts   int NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
  consumed   boolean NOT NULL DEFAULT false,
  version    bigint NOT NULL DEFAULT 0,
  UNIQUE (party_id, purpose)
);

CREATE TABLE identity.sessions (
  id                uuid PRIMARY KEY,
  party_id          uuid NOT NULL REFERENCES identity.parties (id) ON DELETE RESTRICT,
  access_hash       bytea NOT NULL UNIQUE CHECK (length(access_hash) = 32),
  access_expires    timestamptz NOT NULL,
  refresh_hash      bytea NOT NULL UNIQUE CHECK (length(refresh_hash) = 32),
  prev_refresh_hash bytea UNIQUE CHECK (prev_refresh_hash IS NULL OR length(prev_refresh_hash) = 32),
  refresh_expires   timestamptz NOT NULL,
  device_label      text NOT NULL DEFAULT '' CHECK (length(device_label) <= 100),
  created_at        timestamptz NOT NULL,
  revoked_at        timestamptz,
  version           bigint NOT NULL DEFAULT 0
);
CREATE INDEX sessions_party_live ON identity.sessions (party_id) WHERE revoked_at IS NULL;

-- A spent code stays spent (a new code is a new challenge id); a revoked session stays revoked.
CREATE FUNCTION identity.guard_challenge() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.party_id <> OLD.party_id OR NEW.purpose <> OLD.purpose THEN RAISE EXCEPTION 'challenge owner is immutable'; END IF;
  IF NEW.id = OLD.id AND (OLD.consumed AND NOT NEW.consumed OR NEW.attempts < OLD.attempts OR NEW.code_hash <> OLD.code_hash) THEN
    RAISE EXCEPTION 'a challenge cannot be reopened or have its attempts or code reset';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER challenges_guard BEFORE UPDATE ON identity.challenges
  FOR EACH ROW EXECUTE FUNCTION identity.guard_challenge();

CREATE FUNCTION identity.guard_session() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.party_id <> OLD.party_id OR NEW.created_at <> OLD.created_at THEN RAISE EXCEPTION 'session owner is immutable'; END IF;
  IF OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at THEN
    RAISE EXCEPTION 'a revoked session stays revoked';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER sessions_guard BEFORE UPDATE ON identity.sessions
  FOR EACH ROW EXECUTE FUNCTION identity.guard_session();
