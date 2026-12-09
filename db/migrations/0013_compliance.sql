-- Compliance: KYC cases, per-party standing (tier, transaction access), and an audit trail.
-- Personal data lives only in cases.pii_sealed (envelope-encrypted); nothing else here holds it.
CREATE SCHEMA compliance;

CREATE TABLE compliance.cases (
  id           uuid PRIMARY KEY,
  party_id     uuid NOT NULL,
  target_tier  smallint NOT NULL CHECK (target_tier BETWEEN 1 AND 2),
  status       text NOT NULL CHECK (status IN ('submitted','manual_review','approved','rejected')),
  provider_ref text,
  reason_code  text CHECK (reason_code ~ '^[a-z_]{1,40}$'),
  pii_sealed   text NOT NULL CHECK (pii_sealed <> ''),
  submitted_at timestamptz NOT NULL,
  decided_at   timestamptz,
  version      bigint NOT NULL DEFAULT 0,
  CONSTRAINT decided_shape CHECK ((status IN ('approved','rejected')) = (decided_at IS NOT NULL))
);
-- One open case per party: a person cannot be in two verifications at once.
CREATE UNIQUE INDEX cases_one_open ON compliance.cases (party_id) WHERE status IN ('submitted','manual_review');
CREATE INDEX cases_party ON compliance.cases (party_id, submitted_at DESC);

CREATE FUNCTION compliance.guard_case() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'KYC cases are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.party_id <> OLD.party_id OR NEW.target_tier <> OLD.target_tier
     OR NEW.pii_sealed <> OLD.pii_sealed OR NEW.submitted_at <> OLD.submitted_at THEN
    RAISE EXCEPTION 'a KYC case is immutable apart from its progress';
  END IF;
  IF OLD.status IN ('approved','rejected') AND (NEW.status <> OLD.status OR NEW.decided_at IS DISTINCT FROM OLD.decided_at) THEN
    RAISE EXCEPTION 'a decided KYC case stays decided';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER cases_guard BEFORE UPDATE OR DELETE ON compliance.cases FOR EACH ROW EXECUTE FUNCTION compliance.guard_case();
CREATE TRIGGER cases_no_truncate BEFORE TRUNCATE ON compliance.cases FOR EACH STATEMENT EXECUTE FUNCTION compliance.guard_case();

CREATE TABLE compliance.standing (
  party_id       uuid PRIMARY KEY,
  tier           smallint NOT NULL DEFAULT 0 CHECK (tier BETWEEN 0 AND 2),
  access_blocked boolean NOT NULL DEFAULT false,
  updated_at     timestamptz NOT NULL,
  version        bigint NOT NULL DEFAULT 0
);
-- Tier only rises here; lowering one is a deliberate, separate decision (not built yet).
CREATE FUNCTION compliance.guard_standing() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'standing is never deleted'; END IF;
  IF NEW.tier < OLD.tier THEN RAISE EXCEPTION 'KYC tier cannot be lowered here'; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER standing_guard BEFORE UPDATE OR DELETE ON compliance.standing FOR EACH ROW EXECUTE FUNCTION compliance.guard_standing();

-- Append-only: every case step, access change and look at personal data.
CREATE TABLE compliance.events (
  seq        bigserial PRIMARY KEY,
  party_id   uuid NOT NULL,
  case_id    uuid,
  request_id uuid,      -- approval request that carried the change, if any
  actor      uuid,      -- staff member; null for system steps
  action     text NOT NULL CHECK (action IN ('submitted','provider_verified','provider_failed','sent_to_review','approved','rejected',
                                           'access_blocked','access_unblocked','pii_viewed')),
  detail     text NOT NULL DEFAULT '' CHECK (detail ~ '^[a-z_]{0,40}$'),  -- reason codes only, never personal data
  at         timestamptz NOT NULL
);
CREATE UNIQUE INDEX events_once_per_request ON compliance.events (request_id, action) WHERE request_id IS NOT NULL;
CREATE INDEX events_party ON compliance.events (party_id, seq DESC);
CREATE FUNCTION compliance.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'compliance events are append-only'; END $$;
CREATE TRIGGER events_append_only BEFORE UPDATE OR DELETE ON compliance.events FOR EACH ROW EXECUTE FUNCTION compliance.append_only();
CREATE TRIGGER events_no_truncate BEFORE TRUNCATE ON compliance.events FOR EACH STATEMENT EXECUTE FUNCTION compliance.append_only();

-- Decisions that came from an approval must match a real approved request, decided by the actor
-- named here; and access can never be restored without one. Holds even for a direct store call.
CREATE FUNCTION compliance.check_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.action = 'access_unblocked' AND NEW.request_id IS NULL THEN
    RAISE EXCEPTION 'restoring access needs an approved request';
  END IF;
  IF NEW.request_id IS NOT NULL THEN
    IF NEW.action = 'access_unblocked' THEN
      PERFORM 1 FROM approval.requests r WHERE r.id = NEW.request_id AND r.kind = 'access.unblock'
        AND r.subject = NEW.party_id::text AND r.status = 'approved' AND r.decided_by = NEW.actor;
    ELSIF NEW.action IN ('approved','rejected') THEN
      PERFORM 1 FROM approval.requests r WHERE r.id = NEW.request_id AND r.kind = 'kyc.manual'
        AND r.subject = NEW.case_id::text AND r.status = 'approved' AND r.decided_by = NEW.actor;
    ELSE
      RAISE EXCEPTION 'this action does not take an approval request';
    END IF;
    IF NOT FOUND THEN RAISE EXCEPTION 'no approved request matches this compliance decision'; END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER events_check BEFORE INSERT ON compliance.events FOR EACH ROW EXECUTE FUNCTION compliance.check_event();
