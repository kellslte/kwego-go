-- A customer's retried submission finds its first case instead of opening, and paying the
-- provider for, a second one.
ALTER TABLE compliance.cases ADD COLUMN idempotency_key text CHECK (length(idempotency_key) BETWEEN 1 AND 255);
CREATE UNIQUE INDEX cases_idempotency ON compliance.cases (party_id, idempotency_key) WHERE idempotency_key IS NOT NULL;

-- The key, once set, never changes: replay depends on it.
CREATE OR REPLACE FUNCTION compliance.guard_case() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'KYC cases are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.party_id <> OLD.party_id OR NEW.target_tier <> OLD.target_tier
     OR NEW.pii_sealed <> OLD.pii_sealed OR NEW.submitted_at <> OLD.submitted_at
     OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key THEN
    RAISE EXCEPTION 'a KYC case is immutable apart from its progress';
  END IF;
  IF OLD.status IN ('approved','rejected') AND (NEW.status <> OLD.status OR NEW.decided_at IS DISTINCT FROM OLD.decided_at
      OR NEW.provider_session IS DISTINCT FROM OLD.provider_session) THEN
    RAISE EXCEPTION 'a decided KYC case stays decided';
  END IF;
  IF NEW.assured_tier < OLD.assured_tier THEN
    RAISE EXCEPTION 'a verified identity is never un-verified';
  END IF;
  IF OLD.provider_session IS NOT NULL AND NEW.provider_session IS DISTINCT FROM OLD.provider_session THEN
    RAISE EXCEPTION 'the provider session of a case never changes';
  END IF;
  RETURN NEW;
END $$;
