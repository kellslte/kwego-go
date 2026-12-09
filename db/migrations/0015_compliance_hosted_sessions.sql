-- Hosted KYC providers (Didit) run a session the customer completes elsewhere. We keep the
-- provider's session id (so a retry resumes it, never opens a second) and the link for the customer.
ALTER TABLE compliance.cases
  ADD COLUMN provider_session text CHECK (provider_session IS NULL OR length(provider_session) BETWEEN 1 AND 255),
  ADD COLUMN action_url text CHECK (action_url IS NULL OR (length(action_url) <= 2048 AND action_url LIKE 'https://%')),
  ADD COLUMN last_polled_at timestamptz, -- the sweep takes the least recently polled cases first
  ADD COLUMN identity_verified boolean NOT NULL DEFAULT false; -- the provider confirmed identity; only screening remains

-- A decided case's session never changes; an open case's session is write-once once set.
CREATE OR REPLACE FUNCTION compliance.guard_case() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'KYC cases are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.party_id <> OLD.party_id OR NEW.target_tier <> OLD.target_tier
     OR NEW.pii_sealed <> OLD.pii_sealed OR NEW.submitted_at <> OLD.submitted_at THEN
    RAISE EXCEPTION 'a KYC case is immutable apart from its progress';
  END IF;
  IF OLD.status IN ('approved','rejected') AND (NEW.status <> OLD.status OR NEW.decided_at IS DISTINCT FROM OLD.decided_at
      OR NEW.provider_session IS DISTINCT FROM OLD.provider_session) THEN
    RAISE EXCEPTION 'a decided KYC case stays decided';
  END IF;
  IF OLD.identity_verified AND NOT NEW.identity_verified THEN
    RAISE EXCEPTION 'a verified identity is never un-verified';
  END IF;
  IF OLD.provider_session IS NOT NULL AND NEW.provider_session IS DISTINCT FROM OLD.provider_session THEN
    RAISE EXCEPTION 'the provider session of a case never changes';
  END IF;
  RETURN NEW;
END $$;
