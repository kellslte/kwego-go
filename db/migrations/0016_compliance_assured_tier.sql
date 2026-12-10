-- Remember HOW MUCH the provider verified, not just that it did: a retry (screening down) must not
-- pay for the lookup again, and must never treat a Tier 1 answer as covering Tier 2.
ALTER TABLE compliance.cases
  ADD COLUMN assured_tier smallint NOT NULL DEFAULT 0 CHECK (assured_tier BETWEEN 0 AND 2);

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
  IF NEW.assured_tier < OLD.assured_tier THEN
    RAISE EXCEPTION 'a verified identity is never un-verified';
  END IF;
  IF OLD.provider_session IS NOT NULL AND NEW.provider_session IS DISTINCT FROM OLD.provider_session THEN
    RAISE EXCEPTION 'the provider session of a case never changes';
  END IF;
  RETURN NEW;
END $$;

-- No backfill from identity_verified: an answer cached before AML was required of the provider
-- must be asked again rather than screened on trust.
-- identity_verified stays, unused, until a later release drops it (expand, then contract).

-- A hand approval refused by screening is recorded without changing the case.
ALTER TABLE compliance.events DROP CONSTRAINT events_action_check;
ALTER TABLE compliance.events ADD CONSTRAINT events_action_check CHECK (action IN ('submitted','provider_verified','provider_failed',
  'sent_to_review','approved','rejected','access_blocked','access_unblocked','pii_viewed','approval_refused'));

-- A refusal names the request it refused, so that request can never apply. Same match as a decision.
CREATE OR REPLACE FUNCTION compliance.check_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.action = 'access_unblocked' AND NEW.request_id IS NULL THEN
    RAISE EXCEPTION 'restoring access needs an approved request';
  END IF;
  IF NEW.request_id IS NOT NULL THEN
    IF NEW.action = 'access_unblocked' THEN
      PERFORM 1 FROM approval.requests r WHERE r.id = NEW.request_id AND r.kind = 'access.unblock'
        AND r.subject = NEW.party_id::text AND r.status = 'approved' AND r.decided_by = NEW.actor;
    ELSIF NEW.action IN ('approved','rejected','approval_refused') THEN
      PERFORM 1 FROM approval.requests r WHERE r.id = NEW.request_id AND r.kind = 'kyc.manual'
        AND r.subject = NEW.case_id::text AND r.status = 'approved' AND r.decided_by = NEW.actor;
    ELSE
      RAISE EXCEPTION 'this action does not take an approval request';
    END IF;
    IF NOT FOUND THEN RAISE EXCEPTION 'no approved request matches this compliance decision'; END IF;
  END IF;
  RETURN NEW;
END $$;

-- One outcome per request: a refused request can never also be the one that decided the case.
CREATE UNIQUE INDEX events_one_outcome_per_request ON compliance.events (request_id)
  WHERE action IN ('approved','rejected','approval_refused');
CREATE INDEX events_case_refusals ON compliance.events (case_id, seq DESC) WHERE action = 'approval_refused';
