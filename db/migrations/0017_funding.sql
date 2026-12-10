-- Funding: receiving accounts (virtual IBANs) and the money that arrives on them. One IBAN
-- receives every funding currency; the currency belongs to the payin.
CREATE SCHEMA funding;

CREATE TABLE funding.accounts (
  id             uuid PRIMARY KEY,                 -- also the clientOrder sent to the provider
  party_id       uuid NOT NULL,
  provider       text NOT NULL CHECK (provider <> ''),
  status         text NOT NULL CHECK (status IN ('pending','active','failed')),
  iban_sealed    text,
  iban_hash      bytea CHECK (length(iban_hash) = 32),
  local_hash     bytea CHECK (length(local_hash) = 32), -- sort code and account number of a GB IBAN
  submitted_at   timestamptz NOT NULL,             -- last time a create call was claimed
  next_check_at  timestamptz,
  attempts       int NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  version        bigint NOT NULL DEFAULT 0,
  created_at     timestamptz NOT NULL,
  CONSTRAINT active_has_iban CHECK ((status = 'active') = (iban_hash IS NOT NULL AND iban_sealed IS NOT NULL))
);
-- One live account per party, and one owner per IBAN.
CREATE UNIQUE INDEX accounts_one_live ON funding.accounts (party_id, provider) WHERE status <> 'failed';
CREATE UNIQUE INDEX accounts_iban ON funding.accounts (provider, iban_hash);
CREATE UNIQUE INDEX accounts_local ON funding.accounts (provider, local_hash);
CREATE INDEX accounts_due ON funding.accounts (next_check_at) WHERE next_check_at IS NOT NULL;

CREATE FUNCTION funding.guard_account() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'funding accounts are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.party_id <> OLD.party_id OR NEW.provider <> OLD.provider
     OR NEW.created_at <> OLD.created_at THEN
    RAISE EXCEPTION 'funding account identity is immutable';
  END IF;
  IF OLD.status <> 'pending' AND (NEW.status <> OLD.status OR NEW.iban_hash IS DISTINCT FROM OLD.iban_hash
     OR NEW.local_hash IS DISTINCT FROM OLD.local_hash) THEN
    RAISE EXCEPTION 'a settled funding account does not change';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER accounts_guard BEFORE UPDATE OR DELETE ON funding.accounts FOR EACH ROW EXECUTE FUNCTION funding.guard_account();
CREATE TRIGGER accounts_no_truncate BEFORE TRUNCATE ON funding.accounts FOR EACH STATEMENT EXECUTE FUNCTION funding.guard_account();

-- received: known only by its order reference; nothing is owed to anyone yet.
-- confirmed: the provider proved it final and it is bound to a party; the journal is owed.
-- credited: the journal is posted.
CREATE TABLE funding.payins (
  id              uuid PRIMARY KEY,                -- the ledger idempotency identity
  provider        text NOT NULL CHECK (provider <> ''),
  order_reference text NOT NULL CHECK (length(order_reference) BETWEEN 1 AND 100),
  state           text NOT NULL CHECK (state IN ('received','confirmed','credited')),
  reason          text NOT NULL DEFAULT '' CHECK (reason ~ '^[a-z_]{0,40}$'),
  party_id        uuid,
  account_id      uuid REFERENCES funding.accounts(id) ON DELETE RESTRICT,
  amount          bigint CHECK (amount > 0),
  currency        char(3) REFERENCES ref.currencies(code) ON DELETE RESTRICT,
  next_check_at   timestamptz,
  attempts        int NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  version         bigint NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL,
  credited_at     timestamptz,
  UNIQUE (provider, order_reference),
  CONSTRAINT bound_once_confirmed CHECK
    ((state = 'received') = (party_id IS NULL AND account_id IS NULL AND amount IS NULL AND currency IS NULL)),
  CONSTRAINT confirmed_is_complete CHECK
    (state = 'received' OR (party_id IS NOT NULL AND account_id IS NOT NULL AND amount IS NOT NULL AND currency IS NOT NULL)),
  CONSTRAINT credited_shape CHECK ((state = 'credited') = (credited_at IS NOT NULL))
);
CREATE INDEX payins_due ON funding.payins (next_check_at) WHERE next_check_at IS NOT NULL;
CREATE INDEX payins_credited ON funding.payins (credited_at) WHERE state = 'credited';

CREATE FUNCTION funding.guard_payin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN RAISE EXCEPTION 'payins are never deleted'; END IF;
  IF NEW.id <> OLD.id OR NEW.provider <> OLD.provider OR NEW.order_reference <> OLD.order_reference THEN
    RAISE EXCEPTION 'payin identity is immutable';
  END IF;
  IF OLD.state <> 'received' AND (NEW.party_id IS DISTINCT FROM OLD.party_id OR NEW.account_id IS DISTINCT FROM OLD.account_id
     OR NEW.amount IS DISTINCT FROM OLD.amount OR NEW.currency IS DISTINCT FROM OLD.currency) THEN
    RAISE EXCEPTION 'a confirmed payin is immutable';
  END IF;
  IF NEW.state <> OLD.state AND (OLD.state || '>' || NEW.state) NOT IN ('received>confirmed','confirmed>credited') THEN
    RAISE EXCEPTION 'illegal payin transition % -> %', OLD.state, NEW.state;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER payins_guard BEFORE UPDATE OR DELETE ON funding.payins FOR EACH ROW EXECUTE FUNCTION funding.guard_payin();
CREATE TRIGGER payins_no_truncate BEFORE TRUNCATE ON funding.payins FOR EACH STATEMENT EXECUTE FUNCTION funding.guard_payin();

-- Refunds the provider announced, kept whether or not their payin has been seen yet. What state
-- a refund is in is asked from the provider each time.
CREATE TABLE funding.refunds (
  provider         text NOT NULL CHECK (provider <> ''),
  refund_reference text NOT NULL CHECK (length(refund_reference) BETWEEN 1 AND 100),
  order_reference  text NOT NULL CHECK (length(order_reference) BETWEEN 1 AND 100), -- the payin
  created_at       timestamptz NOT NULL,
  PRIMARY KEY (provider, refund_reference)
);
CREATE INDEX refunds_order ON funding.refunds (provider, order_reference);
CREATE FUNCTION funding.guard_refund() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'announced refunds are append-only'; END $$;
CREATE TRIGGER refunds_append_only BEFORE UPDATE OR DELETE ON funding.refunds FOR EACH ROW EXECUTE FUNCTION funding.guard_refund();
CREATE TRIGGER refunds_no_truncate BEFORE TRUNCATE ON funding.refunds FOR EACH STATEMENT EXECUTE FUNCTION funding.guard_refund();
