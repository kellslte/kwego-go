-- Every comparison with the provider's transaction report: the evidence that a period was
-- covered, and what disagreed.
CREATE TABLE funding.reconciliations (
  seq         bigserial PRIMARY KEY,
  provider    text NOT NULL CHECK (provider <> ''),
  period_from timestamptz NOT NULL,
  period_to   timestamptz NOT NULL CHECK (period_to > period_from),
  matched     int NOT NULL CHECK (matched >= 0),
  differences int NOT NULL CHECK (differences >= 0),
  ran_at      timestamptz NOT NULL
);
CREATE INDEX reconciliations_period ON funding.reconciliations (provider, period_to DESC);
CREATE FUNCTION funding.guard_reconciliation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'reconciliation runs are append-only'; END $$;
CREATE TRIGGER reconciliations_append_only BEFORE UPDATE OR DELETE ON funding.reconciliations FOR EACH ROW EXECUTE FUNCTION funding.guard_reconciliation();
CREATE TRIGGER reconciliations_no_truncate BEFORE TRUNCATE ON funding.reconciliations FOR EACH STATEMENT EXECUTE FUNCTION funding.guard_reconciliation();

CREATE TABLE funding.differences (
  provider        text NOT NULL CHECK (provider <> ''),
  order_reference text NOT NULL CHECK (length(order_reference) BETWEEN 1 AND 100),
  kind            text NOT NULL CHECK (kind IN ('not_credited','amount_mismatch','reversed_after_credit','not_confirmed','provider_reversal','refund_unchecked','credit_unchecked')),
  amount          bigint CHECK (amount > 0), -- what the provider reports; null when unreadable
  currency        char(3) REFERENCES ref.currencies(code) ON DELETE RESTRICT,
  first_seen_at   timestamptz NOT NULL,
  last_seen_at    timestamptz NOT NULL,
  resolved_at     timestamptz,
  PRIMARY KEY (provider, order_reference, kind),
  CONSTRAINT amount_has_currency CHECK ((amount IS NULL) = (currency IS NULL))
);
CREATE FUNCTION funding.guard_difference() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'reconciliation differences are never deleted'; END IF;
  IF NEW.provider <> OLD.provider OR NEW.order_reference <> OLD.order_reference OR NEW.kind <> OLD.kind
     OR (NEW.first_seen_at <> OLD.first_seen_at AND OLD.resolved_at IS NULL) THEN
    RAISE EXCEPTION 'a difference keeps its identity';
  END IF;
  -- Only a missing credit and a failed lookup close without a person, and there is no staff
  -- resolution yet.
  IF NEW.resolved_at IS NOT NULL AND NEW.kind NOT IN ('not_credited','refund_unchecked','credit_unchecked') THEN
    RAISE EXCEPTION 'this difference needs a person';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER differences_guard BEFORE UPDATE OR DELETE ON funding.differences FOR EACH ROW EXECUTE FUNCTION funding.guard_difference();
CREATE TRIGGER differences_no_truncate BEFORE TRUNCATE ON funding.differences FOR EACH STATEMENT EXECUTE FUNCTION funding.guard_difference();
