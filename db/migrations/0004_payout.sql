-- The payout context: one row per payout, a state machine the database also enforces.

CREATE SCHEMA payout;

CREATE TABLE payout.payouts (
  id                    uuid PRIMARY KEY,
  party_id              uuid    NOT NULL,
  quote_id              uuid    NOT NULL UNIQUE,   -- one payout per quote, ever
  beneficiary_id        uuid    NOT NULL,
  amount                bigint  NOT NULL CHECK (amount > 0),
  currency              char(3) NOT NULL REFERENCES ref.currencies(code) ON DELETE RESTRICT,
  provider              text    NOT NULL CHECK (provider <> ''),
  claim_key             text    NOT NULL UNIQUE,   -- server generated; the provider's idempotency reference
  state                 text    NOT NULL CHECK (state IN
    ('requested','reserving','rejected','reserved','submitting','submitted','settled','failed','uncertain','released','reversed')),
  provider_reference    text,
  failure_code          text,
  submission_started_at timestamptz,
  ledger_done           boolean NOT NULL DEFAULT true,  -- false while a settle/release/reverse journal is still owed
  version               bigint  NOT NULL DEFAULT 0,
  created_at            timestamptz NOT NULL,
  updated_at            timestamptz NOT NULL,

  -- "We may have called the provider" is recorded exactly when the state says so.
  -- This is also what makes `released` impossible after a submission.
  CONSTRAINT submission_marker_matches_state CHECK
    ((state IN ('requested','reserving','reserved','released','rejected')) = (submission_started_at IS NULL)),
  CONSTRAINT ledger_pending_only_when_owed CHECK
    (ledger_done OR state IN ('settled','released','reversed','rejected'))
);
CREATE INDEX payouts_state_updated ON payout.payouts (state, updated_at);
CREATE INDEX payouts_ledger_pending ON payout.payouts (updated_at) WHERE NOT ledger_done;
CREATE INDEX payouts_party ON payout.payouts (party_id, created_at DESC);

-- The state machine, a second time: identity is immutable, the submission
-- marker never clears, and only the transitions the domain allows can happen.
CREATE FUNCTION payout.guard_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.id <> OLD.id OR NEW.party_id <> OLD.party_id OR NEW.quote_id <> OLD.quote_id
     OR NEW.beneficiary_id <> OLD.beneficiary_id OR NEW.amount <> OLD.amount
     OR NEW.currency <> OLD.currency OR NEW.provider <> OLD.provider
     OR NEW.claim_key <> OLD.claim_key OR NEW.created_at <> OLD.created_at THEN
    RAISE EXCEPTION 'payout identity is immutable';
  END IF;
  -- Evidence is write-once: a reference or failure code that was recorded is never rewritten,
  -- and a finished journal is never reopened without a state change.
  IF COALESCE(OLD.provider_reference, '') <> '' AND NEW.provider_reference IS DISTINCT FROM OLD.provider_reference THEN
    RAISE EXCEPTION 'provider reference is write-once';
  END IF;
  IF COALESCE(OLD.failure_code, '') <> '' AND NEW.failure_code IS DISTINCT FROM OLD.failure_code THEN
    RAISE EXCEPTION 'failure code is write-once';
  END IF;
  IF OLD.ledger_done AND NOT NEW.ledger_done AND NEW.state = OLD.state THEN
    RAISE EXCEPTION 'a finished ledger journal cannot be reopened';
  END IF;
  IF OLD.submission_started_at IS NOT NULL
     AND NEW.submission_started_at IS DISTINCT FROM OLD.submission_started_at THEN
    RAISE EXCEPTION 'submission marker is immutable once set';
  END IF;
  IF NEW.state <> OLD.state AND (OLD.state || '>' || NEW.state) <> ALL (ARRAY[
      'requested>reserving','reserving>reserved','reserving>rejected',
      'reserved>submitting','reserved>released',
      'submitting>submitted','submitting>failed','submitting>uncertain','submitting>settled',
      'submitted>failed','submitted>settled',
      'uncertain>submitted','uncertain>failed','uncertain>settled',
      'failed>reversed']) THEN
    RAISE EXCEPTION 'illegal payout transition % -> %', OLD.state, NEW.state;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER payouts_guard_update BEFORE UPDATE ON payout.payouts
  FOR EACH ROW EXECUTE FUNCTION payout.guard_update();

CREATE FUNCTION payout.reject_delete() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'payouts are never deleted'; END $$;
CREATE TRIGGER payouts_no_delete BEFORE DELETE ON payout.payouts FOR EACH ROW EXECUTE FUNCTION payout.reject_delete();
CREATE TRIGGER payouts_no_truncate BEFORE TRUNCATE ON payout.payouts FOR EACH STATEMENT EXECUTE FUNCTION payout.reject_delete();
