-- Staff: people who work at the company. Never customer parties (spec 12.2): own tables, own
-- credentials, a mandatory second factor and short sessions.
CREATE SCHEMA staff;

CREATE TABLE staff.members (
  id         uuid PRIMARY KEY,
  email      text NOT NULL CHECK (email = lower(btrim(email)) AND length(email) BETWEEN 3 AND 254),
  name       text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),
  roles      text[] NOT NULL CHECK (cardinality(roles) >= 1 AND roles <@ ARRAY[
               'payout_ops','payout_approver','compliance_officer','compliance_approver',
               'controls_admin','controls_approver','staff_admin','auditor']),
  status     text NOT NULL CHECK (status IN ('active','disabled')),
  created_at timestamptz NOT NULL
);
CREATE UNIQUE INDEX members_email ON staff.members (email);

-- Identity and roles never change here (a role grant is a four-eyes change made elsewhere);
-- status moves only active -> disabled -> active by deliberate act; members are never deleted.
CREATE FUNCTION staff.guard_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'staff members are never deleted (disable them)'; END IF;
  IF NEW.id <> OLD.id OR NEW.email <> OLD.email OR NEW.created_at <> OLD.created_at OR NEW.roles IS DISTINCT FROM OLD.roles THEN
    RAISE EXCEPTION 'staff identity fields and roles are immutable here';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER members_guard BEFORE UPDATE OR DELETE ON staff.members
  FOR EACH ROW EXECUTE FUNCTION staff.guard_member();
CREATE TRIGGER members_no_truncate BEFORE TRUNCATE ON staff.members
  FOR EACH STATEMENT EXECUTE FUNCTION staff.guard_member();

CREATE TABLE staff.credentials (
  staff_id       uuid PRIMARY KEY REFERENCES staff.members (id) ON DELETE RESTRICT,
  hash           text NOT NULL CHECK (hash LIKE '$argon2id$%'),
  totp_sealed    text NOT NULL CHECK (totp_sealed <> ''),   -- envelope-encrypted, never the raw secret
  totp_last_step bigint NOT NULL DEFAULT 0 CHECK (totp_last_step >= 0), -- a code is single use
  failed         int NOT NULL DEFAULT 0 CHECK (failed >= 0),
  locked_until   timestamptz
);
-- A used time step never goes back, so a replayed code cannot be accepted.
CREATE FUNCTION staff.guard_credential() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'staff credentials are never deleted'; END IF;
  IF NEW.totp_last_step < OLD.totp_last_step THEN RAISE EXCEPTION 'totp step cannot go backwards'; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER credentials_guard BEFORE UPDATE OR DELETE ON staff.credentials
  FOR EACH ROW EXECUTE FUNCTION staff.guard_credential();

CREATE TABLE staff.sessions (
  id          uuid PRIMARY KEY,
  staff_id    uuid NOT NULL REFERENCES staff.members (id) ON DELETE RESTRICT,
  access_hash bytea NOT NULL UNIQUE CHECK (length(access_hash) = 32),
  created_at  timestamptz NOT NULL,
  expires_at  timestamptz NOT NULL,
  revoked_at  timestamptz,
  CONSTRAINT staff_session_short CHECK (expires_at <= created_at + interval '12 hours')
);
CREATE INDEX staff_sessions_staff ON staff.sessions (staff_id);
CREATE FUNCTION staff.guard_session() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'staff sessions are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.staff_id <> OLD.staff_id OR NEW.access_hash <> OLD.access_hash
     OR NEW.created_at <> OLD.created_at OR NEW.expires_at <> OLD.expires_at THEN
    RAISE EXCEPTION 'staff session is immutable apart from revocation';
  END IF;
  IF OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at THEN
    RAISE EXCEPTION 'a revoked session stays revoked';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER sessions_guard BEFORE UPDATE OR DELETE ON staff.sessions
  FOR EACH ROW EXECUTE FUNCTION staff.guard_session();

-- Who created or disabled a staff member, and which roles they were given. Append-only.
CREATE TABLE staff.events (
  seq      bigserial PRIMARY KEY,
  staff_id uuid NOT NULL REFERENCES staff.members (id) ON DELETE RESTRICT,
  action   text NOT NULL CHECK (action IN ('enrolled','disabled','enabled','unlocked')),
  detail   text NOT NULL DEFAULT '' CHECK (length(detail) <= 200),  -- the roles granted
  operator text NOT NULL CHECK (length(btrim(operator)) BETWEEN 1 AND 100),
  at       timestamptz NOT NULL
);
CREATE FUNCTION staff.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'staff events are append-only'; END $$;
CREATE TRIGGER events_append_only BEFORE UPDATE OR DELETE ON staff.events FOR EACH ROW EXECUTE FUNCTION staff.append_only();
CREATE TRIGGER events_no_truncate BEFORE TRUNCATE ON staff.events FOR EACH STATEMENT EXECUTE FUNCTION staff.append_only();
