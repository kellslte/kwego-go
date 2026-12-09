-- The ledger: double-entry, append-only, balances checked by the database.

CREATE SCHEMA ledger;

CREATE TABLE ledger.accounts (
  id         uuid PRIMARY KEY,
  party_id   uuid,  -- NULL for platform-owned accounts
  kind       text NOT NULL CHECK (kind IN
             ('customer_wallet','provider_clearing','payout_in_flight','fee_revenue','suspense','reserve','equity_opening')),
  currency   char(3) NOT NULL REFERENCES ref.currencies(code) ON DELETE RESTRICT,
  -- Distinguishes platform accounts of one kind (e.g. one clearing account per provider).
  label      text NOT NULL DEFAULT '',
  status     text NOT NULL DEFAULT 'active' CHECK (status IN ('active','frozen','closed')),
  created_at timestamptz NOT NULL DEFAULT now(),
  CHECK (kind <> 'customer_wallet' OR party_id IS NOT NULL),
  UNIQUE NULLS NOT DISTINCT (party_id, kind, currency, label)
);

CREATE TABLE ledger.balances (
  account_id  uuid   PRIMARY KEY REFERENCES ledger.accounts(id) ON DELETE RESTRICT,
  balance     bigint NOT NULL DEFAULT 0,
  min_balance bigint NOT NULL DEFAULT 0 CHECK (min_balance <= 0),
  version     bigint NOT NULL DEFAULT 0,
  CONSTRAINT balance_above_minimum CHECK (balance >= min_balance)
);

CREATE TABLE ledger.journals (
  id              uuid PRIMARY KEY,
  idempotency_key text  NOT NULL UNIQUE,
  request_hash    bytea NOT NULL,  -- content fingerprint: same key + different content is refused
  kind            text  NOT NULL,
  reference_type  text  NOT NULL,
  reference_id    uuid  NOT NULL,
  posted_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX journals_reference ON ledger.journals (reference_type, reference_id);

CREATE TABLE ledger.entries (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  journal_id uuid    NOT NULL REFERENCES ledger.journals(id) ON DELETE RESTRICT,
  account_id uuid    NOT NULL REFERENCES ledger.accounts(id) ON DELETE RESTRICT,
  currency   char(3) NOT NULL REFERENCES ref.currencies(code) ON DELETE RESTRICT,
  amount     bigint  NOT NULL CHECK (amount <> 0)  -- signed minor units
);
CREATE INDEX entries_account ON ledger.entries (account_id, id);
CREATE INDEX entries_journal ON ledger.entries (journal_id);

-- Append-only: corrections are new journals, never edits.
CREATE FUNCTION ledger.reject_mutation() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'ledger rows are immutable (% on %)', TG_OP, TG_TABLE_NAME; END $$;

CREATE TRIGGER entries_immutable  BEFORE UPDATE OR DELETE ON ledger.entries  FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER journals_immutable BEFORE UPDATE OR DELETE ON ledger.journals FOR EACH ROW EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER entries_no_truncate  BEFORE TRUNCATE ON ledger.entries  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();
CREATE TRIGGER journals_no_truncate BEFORE TRUNCATE ON ledger.journals FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_mutation();

-- Every journal balances to zero per currency, checked at commit.
CREATE FUNCTION ledger.assert_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM ledger.entries WHERE journal_id = NEW.journal_id
             GROUP BY currency HAVING sum(amount) <> 0) THEN
    RAISE EXCEPTION 'journal % does not balance', NEW.journal_id;
  END IF;
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entries_balanced AFTER INSERT ON ledger.entries
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.assert_balanced();
