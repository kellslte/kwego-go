-- Approval: generic four-eyes change requests. Someone asks, a different person decides, the owning
-- context applies the change once. Every step is recorded in an append-only event log.
CREATE SCHEMA approval;

CREATE TABLE approval.requests (
  id           uuid PRIMARY KEY,
  kind         text NOT NULL CHECK (kind ~ '^[a-z][a-z0-9_.]{1,62}$'),
  subject      text NOT NULL CHECK (length(subject) BETWEEN 1 AND 200),
  payload      jsonb NOT NULL,
  reason       text NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 1000),
  requested_by uuid NOT NULL,
  requested_at timestamptz NOT NULL,
  expires_at   timestamptz NOT NULL,
  status       text NOT NULL CHECK (status IN ('pending','approved','applied','rejected','expired','apply_failed')),
  decided_by   uuid,
  decided_at   timestamptz,
  decision_note text,
  applied_at   timestamptz,
  apply_attempts int NOT NULL DEFAULT 0 CHECK (apply_attempts >= 0),
  version      bigint NOT NULL DEFAULT 0,
  CONSTRAINT expiry_after_request CHECK (expires_at > requested_at),
  -- The four-eyes rule, enforced where no code path can skip it.
  CONSTRAINT four_eyes CHECK (decided_by IS NULL OR decided_by <> requested_by),
  CONSTRAINT decision_shape CHECK (
    (status IN ('pending','expired') AND decided_by IS NULL AND applied_at IS NULL)
    OR (status IN ('approved','rejected','apply_failed') AND decided_by IS NOT NULL AND decided_at IS NOT NULL AND applied_at IS NULL)
    OR (status = 'applied' AND decided_by IS NOT NULL AND decided_at IS NOT NULL AND applied_at IS NOT NULL))
);
-- One open request per thing being changed.
CREATE UNIQUE INDEX requests_one_open ON approval.requests (kind, subject) WHERE status IN ('pending','approved');
CREATE INDEX requests_status ON approval.requests (status, requested_at);

CREATE FUNCTION approval.guard_request() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'approval requests are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.kind <> OLD.kind OR NEW.subject <> OLD.subject OR NEW.payload <> OLD.payload
     OR NEW.requested_by <> OLD.requested_by OR NEW.requested_at <> OLD.requested_at
     OR NEW.expires_at <> OLD.expires_at OR NEW.reason <> OLD.reason THEN
    RAISE EXCEPTION 'an approval request is immutable apart from its decision';
  END IF;
  IF OLD.status IN ('applied','rejected','expired','apply_failed') AND NEW.status <> OLD.status THEN
    RAISE EXCEPTION 'a finished approval request stays finished';
  END IF;
  IF OLD.decided_by IS NOT NULL AND NEW.decided_by IS DISTINCT FROM OLD.decided_by THEN
    RAISE EXCEPTION 'the decision cannot be changed';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER requests_guard BEFORE UPDATE OR DELETE ON approval.requests
  FOR EACH ROW EXECUTE FUNCTION approval.guard_request();
CREATE TRIGGER requests_no_truncate BEFORE TRUNCATE ON approval.requests
  FOR EACH STATEMENT EXECUTE FUNCTION approval.guard_request();

CREATE TABLE approval.events (
  seq        bigserial PRIMARY KEY,
  request_id uuid NOT NULL REFERENCES approval.requests (id) ON DELETE RESTRICT,
  at         timestamptz NOT NULL,
  actor      uuid,   -- null for system steps (expiry, apply)
  action     text NOT NULL CHECK (action IN ('requested','approved','rejected','expired','applied','apply_failed','apply_abandoned')),
  note       text NOT NULL DEFAULT ''
);
CREATE FUNCTION approval.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'approval events are append-only'; END $$;
CREATE TRIGGER events_append_only BEFORE UPDATE OR DELETE ON approval.events
  FOR EACH ROW EXECUTE FUNCTION approval.append_only();
CREATE TRIGGER events_no_truncate BEFORE TRUNCATE ON approval.events
  FOR EACH STATEMENT EXECUTE FUNCTION approval.append_only();
