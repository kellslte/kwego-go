-- An entry's currency must be its account's currency, enforced by the database.
ALTER TABLE ledger.accounts ADD CONSTRAINT accounts_id_currency_key UNIQUE (id, currency);
ALTER TABLE ledger.entries  ADD CONSTRAINT entries_account_currency_fkey
  FOREIGN KEY (account_id, currency) REFERENCES ledger.accounts (id, currency) ON DELETE RESTRICT;
