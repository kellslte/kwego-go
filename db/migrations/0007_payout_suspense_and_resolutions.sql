-- Where a returned payout's funds went, and the staff resolutions (four-eyes) that
-- settle what the system cannot decide alone.

ALTER TABLE payout.payouts ADD COLUMN return_route text NOT NULL DEFAULT ''
  CHECK (return_route IN ('', 'suspense', 'suspense_released'));
ALTER TABLE payout.payouts ADD CONSTRAINT return_route_only_after_return
  CHECK (return_route = '' OR state IN ('released', 'reversed', 'rejected'));
ALTER TABLE payout.payouts ADD CONSTRAINT return_route_means_ledger_done
  CHECK (return_route = '' OR ledger_done);
CREATE INDEX payouts_parked ON payout.payouts (updated_at) WHERE return_route = 'suspense';

-- The route only moves forward: wallet -> suspense -> released from suspense.
CREATE FUNCTION payout.guard_return_route() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.return_route <> OLD.return_route
     AND (OLD.return_route || '>' || NEW.return_route) <> ALL (ARRAY['>suspense', 'suspense>suspense_released']) THEN
    RAISE EXCEPTION 'illegal return route change % -> %', OLD.return_route, NEW.return_route;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER payouts_guard_return_route BEFORE UPDATE ON payout.payouts
  FOR EACH ROW EXECUTE FUNCTION payout.guard_return_route();

CREATE TABLE payout.resolutions (
  id           uuid PRIMARY KEY,
  payout_id    uuid NOT NULL REFERENCES payout.payouts(id) ON DELETE RESTRICT,
  action       text NOT NULL CHECK (action IN ('settled', 'failed', 'release_suspense')),
  reason       text NOT NULL CHECK (reason <> '' AND length(reason) <= 500),
  evidence     text NOT NULL CHECK (evidence <> '' AND length(evidence) <= 500),
  requested_by uuid NOT NULL,
  requested_at timestamptz NOT NULL,
  status       text NOT NULL CHECK (status IN ('open', 'approved', 'rejected', 'applied', 'void')),
  decided_by   uuid,
  decided_at   timestamptz,
  applied_at   timestamptz,
  version      bigint NOT NULL DEFAULT 0,

  -- Four-eyes, enforced by the database as well as the domain.
  CONSTRAINT four_eyes CHECK (decided_by IS NULL OR decided_by <> requested_by),
  CONSTRAINT status_matches_fields CHECK (
       (status = 'open'                   AND decided_by IS NULL     AND decided_at IS NULL     AND applied_at IS NULL)
    OR (status IN ('approved', 'rejected', 'void') AND decided_by IS NOT NULL AND decided_at IS NOT NULL AND applied_at IS NULL)
    OR (status = 'applied'                 AND decided_by IS NOT NULL AND decided_at IS NOT NULL AND applied_at IS NOT NULL))
);
-- One live resolution per payout: open, or approved but not yet carried out.
CREATE UNIQUE INDEX one_live_resolution ON payout.resolutions (payout_id) WHERE status IN ('open', 'approved');
CREATE INDEX resolutions_status ON payout.resolutions (status, requested_at);

-- An audit trail: requests are never rewritten or removed; they only move forward.
CREATE FUNCTION payout.guard_resolution() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN
    RAISE EXCEPTION 'resolutions are an audit trail (% refused)', TG_OP;
  END IF;
  IF NEW.id <> OLD.id OR NEW.payout_id <> OLD.payout_id OR NEW.action <> OLD.action OR NEW.reason <> OLD.reason
     OR NEW.evidence <> OLD.evidence OR NEW.requested_by <> OLD.requested_by OR NEW.requested_at <> OLD.requested_at THEN
    RAISE EXCEPTION 'a resolution request is immutable';
  END IF;
  IF OLD.status IN ('rejected', 'applied', 'void') THEN
    RAISE EXCEPTION 'a % resolution is final', OLD.status;
  END IF;
  IF (OLD.decided_by IS NOT NULL AND (NEW.decided_by IS DISTINCT FROM OLD.decided_by OR NEW.decided_at IS DISTINCT FROM OLD.decided_at)) THEN
    RAISE EXCEPTION 'the decision on a resolution is immutable';
  END IF;
  IF NEW.status <> OLD.status AND (OLD.status || '>' || NEW.status) <> ALL (ARRAY['open>approved', 'open>rejected', 'approved>applied', 'approved>void']) THEN
    RAISE EXCEPTION 'illegal resolution transition % -> %', OLD.status, NEW.status;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER resolutions_guard BEFORE UPDATE OR DELETE ON payout.resolutions
  FOR EACH ROW EXECUTE FUNCTION payout.guard_resolution();
CREATE TRIGGER resolutions_no_truncate BEFORE TRUNCATE ON payout.resolutions
  FOR EACH STATEMENT EXECUTE FUNCTION payout.guard_resolution();
