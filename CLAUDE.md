# CLAUDE.md — Local Build Standards (this machine only)

Supplements `AGENTS.md` (access control, git flow, secrets, terminology, architecture rules — read that too). This file governs _how_ code gets built here, not access. All documentation and planning lives in `docs/` (index: `docs/README.md`). The design is specified in `docs/spec/platform-spec.md` and the phased plan is `docs/plan/implementation-plan.md`. The original audit and specs are confidential and are not in this public repository; the spec carries everything from them that the code needs. `docs/adr/` records decisions taken, and `docs/invariants.md` is the charter every money feature must keep. The Laravel application is a reference only.

## Ponytail — required for new features and refactors

Run ponytail-full discipline on every new feature and every refactor: does it need to exist → reuse what's here → stdlib → native platform → installed dep → one line → minimum code, in that order. Mark deliberate shortcuts with a `ponytail:` comment naming the ceiling and upgrade path instead of silently cutting a corner (the migration runner and hand-written SQL already do).

**Never apply the lazy ladder to:** money math, ledger and balance writes, authorization, webhook/callback verification, idempotency, encryption. Those get the full, hardened version every time — ponytail trims boilerplate, never correctness.

## Every feature/refactor ships hardened, not just working

Before calling a change done, check it against:

- **Race conditions** — concurrent requests touching the same row/resource use a conditional update (`WHERE state = $expected`, check rows affected) or `SELECT … FOR UPDATE` in a deterministic order, or the code says in a comment why neither is needed. Multi-account postings go through `ledger/app` only, which already orders locks. For anything calling an external provider, use the payout claim pattern (spec §8.2): durable intent first, claim key from server state, provider call outside any transaction, outcome recorded after. Do not invent a new one.
- **Security** — trust boundaries validated, authorization checked, no client-supplied amount/currency/ownership/role/status trusted (see AGENTS.md and `docs/invariants.md`).
- **Functionality hardening** — obvious edge cases covered: expiry, duplicate/retry, wrong owner, insufficient balance, provider timeout or uncertain outcome.

If an existing code path you're touching could be better — safer, correctly ordered, less racy — make it better as part of the change. Don't leave a known-worse pattern in place just because the ticket didn't name it.

## Money correctness — non-negotiable

This is a financial app. For any change touching balances, transfers, payouts, fees, or exchange rates:

- Debit/credit and the record of it happen atomically, in one ledger journal.
- The reservation happens before any external provider call — never after. Never re-debit on top of a reservation already taken.
- On an uncertain provider outcome, don't guess: record `uncertain` and flag for reconciliation. Never auto-refund a maybe-success; only a pre-submission failure may release a reservation.
- Execution/idempotency identity comes from server-generated state, never client input.
- Money is `money.Money` (int64 minor units + currency). No floats, no `strconv.ParseFloat`, no `math.Round` on amounts. Rates are exact (integer ratio or scaled decimal) with an explicit rounding mode.
- Add a test for: expired/stale state, wrong owner, balance changed mid-flow, and concurrent/duplicate authorization.

## Go standards

- `gofmt`, `go vet`, `golangci-lint run`, `staticcheck ./...` and `govulncheck ./...` are all installed and must be clean before sign-off; `-race` on every test run. Do not silence a linter without a `//nolint:<name> // reason` that names why it is safe.
- Constructors enforce invariants; types make illegal states unrepresentable. Names are domain words (`Payout`, `Reserve`, `Settle`), never `Manager`, `Helper`, `Process`.
- Tests: pure domain tests first, then use-case tests with in-memory fakes, then PostgreSQL integration tests through `pgtest` (one throwaway database per test). A fake must pass the same port contract suite as the real adapter. Concurrency and property tests for anything that moves money; see `internal/ledger/adapters/postgres/store_test.go` as the pattern.
- New HTTP responses follow `docs/api-conventions.md`; errors go through `internal/platform/problem`; money goes out as `money.Wire`.
- The database is a second line of defence: put every invariant that fits a `CHECK`, `UNIQUE`, foreign key (`ON DELETE RESTRICT`) or trigger there as well as in the domain.
- The architecture test must stay green and must not be loosened to let a change through; restructure the change instead.

## Code review — required before sign-off

No feature or refactor is done until it has been through a code review. Before calling it complete, run the `code-review` skill (`/code-review high` at minimum for anything touching money, auth, webhooks, idempotency, KYC/PII, or provider integrations) against the full diff, fix every confirmed finding, and re-run the review until it comes back clean.

The review must specifically check, beyond general correctness:

- **Every execution path, not just the happy one.** A guard added to a routing/selection layer must also hold at the execution boundary (direct calls, alternative routes, retries, the worker). Feature flags and allow-lists must be authoritative wherever the thing can be reached.
- **Idempotency of every provider-mutating call** — stable server-generated references, no per-retry UUIDs, no duplicate provider objects (entities, counterparties, transfers, accounts) under retry or concurrency.
- **Terminal-state and ordering safety** — late, duplicate, or out-of-order webhooks cannot resurrect a failed/refunded/deleted record or overwrite newer state.
- **Readiness fails closed** — an enabled row is not the same as operationally ready; missing config means not ready.
- **Sensitive data** — PII/KYC/card data encrypted or not persisted, never logged, never returned beyond what the client needs.
- **Financial precision** — no floats in money math or comparisons; unknown provider statuses fail closed.

Include the actual validation evidence (test counts per package, `golangci-lint`/`staticcheck`/`govulncheck` results, `git diff --check`, secret scan) in the PR description — not a summary claim.

## UI work

For any UI/frontend edit (the back office, if built with templ/htmx or an SPA), use the `ui-ux-pro-max` skill for design decisions and the `impeccable` skill for the final polish pass before calling it done.
