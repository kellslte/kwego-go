# ADR 0001: Architecture baseline

Status: proposed (draft until the owner signs off Phase 0). Source: spec v1 (confidential, kept outside this repository); current spec: [`docs/spec/platform-spec.md`](../spec/platform-spec.md).

## Decisions taken for the scaffold

- Modular monolith: `cmd/api`, `cmd/worker`, `cmd/migrate`; contexts under `internal/<context>/{domain,app,adapters}`; shared kernel under `internal/platform`.
- The dependency rule is enforced by `test/arch`, not by convention.
- Plain Go (`net/http`, `pgx`). No web framework in the core. Laravel Go is beta; reassess as a delivery adapter at 1.0.
- Money is `int64` minor units plus a currency (`internal/platform/money`). No floats.
- Ledger first: double-entry, append-only, balances protected by a `CHECK`, journals balanced by a deferred constraint trigger, idempotency by a unique key plus a content fingerprint.
- Migrations: forward-only SQL embedded in `db/`, applied by `cmd/migrate` (own 40-line runner). Revisit goose/atlas if down-migrations or checksum drift detection are needed.
- Queries: hand-written pgx for now. Adopt `sqlc` when the query count justifies it.

## Deviations from the spec's draft DDL

- `ledger.accounts` gained a `label` column and the uniqueness is `(party_id, kind, currency, label)`; the draft's `(party_id, kind, currency)` would have allowed only one clearing account per currency across all providers.
- `ledger.journals` gained `request_hash` so a reused key with different content is refused rather than replayed.
- `ledger.balances.min_balance` has `CHECK (min_balance <= 0)`.
- `TRUNCATE` on ledger tables is rejected by trigger, like `UPDATE`/`DELETE`.
- Accounts that are not `active` accept no postings. Revisit for reversals into frozen accounts.

## Not built yet (deliberately)
Outbox relay and webhook inbox processing (tables exist), the eligibility policy implementation (the payout context depends on a port), pricing/quotes and beneficiaries (ports with test fakes), any real provider adapter, authentication, OpenAPI. See ADR 0004 for the payout context.
