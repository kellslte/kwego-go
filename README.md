# KwegoFx

**Cross-border money movement on a ledger you can audit.** Go · PostgreSQL · modular monolith

![status](https://img.shields.io/badge/status-pre--production-F59E0B?style=flat-square)

![money](https://img.shields.io/badge/live%20money-not%20enabled-DC2626?style=flat-square)

![go](https://img.shields.io/badge/Go-1.27-0047B7?style=flat-square)

![postgres](https://img.shields.io/badge/PostgreSQL-18-25A9E0?style=flat-square)

![checks](https://img.shields.io/badge/vet%20%7C%20lint%20%7C%20staticcheck%20%7C%20govulncheck-required-0C56DB?style=flat-square)

![race](https://img.shields.io/badge/tests-%E2%80%91race-0C56DB?style=flat-square)

---

> **Where things stand.** The ledger and payout contexts are built and contract-tested. There is no live provider, no authentication and no customer traffic. The only provider is `reference`, which talks to a local sandbox that moves no money. Everything below tells you how to add to this safely. Brand colours: `#0047B7` · `#25A9E0` · `#0C56DB`.

## Your first integration in days, not weeks

Read these in order. Each is short.

1. [**Quickstart**](#quickstart): run everything locally in ten minutes.
2. [**The map**](#the-map) and [**the five rules**](#the-five-rules): where code goes and what it may touch.
3. [**Add a provider**](#add-a-provider): the step-by-step. A provider is one file (a _dialect_) plus one catalog line. You do not write transport, signing checks, retries, idempotency or state handling; the kit already does.
4. [**Before you open a PR**](#before-you-open-a-pr): the checklist reviewers use.

Deeper: [`docs/README.md`](docs/README.md) (index), [`docs/spec/platform-spec.md`](docs/spec/platform-spec.md) (the design), [`docs/plan/implementation-plan.md`](docs/plan/implementation-plan.md) (what is built and what is next), `docs/adr/` (why), `docs/invariants.md` (what must always hold), `docs/operations.md` (alerts, runbooks), [`AGENTS.md`](AGENTS.md) and [`CLAUDE.md`](CLAUDE.md) (working rules).

## Quickstart

You need Go 1.27, Docker, `golangci-lint`, `staticcheck`, `govulncheck`.

```sh
make db-up        # throwaway PostgreSQL 18 on 127.0.0.1:55432 (tests only)
make check        # vet, lint, staticcheck, govulncheck, all tests with -race
```

If `make check` is green you are set up. Tests create and drop their own `kwego_test_*` databases; they never touch anything else. Never point `KWEGO_TEST_DSN` at a shared server.

Run the whole payout loop against the sandbox (three terminals, no credentials; the values below are local throwaways):

```sh
# 1  a fake provider that moves no money
KWEGO_SANDBOX_SECRET=local-only-secret-0123456789 make sandbox

# 2  create a database and migrate it (use your own local database)
export KWEGO_DATABASE_URL='postgres://postgres:kwegogo_local_only@127.0.0.1:55432/postgres?sslmode=disable'
make migrate

# 3  the worker (sweeps, reconciles, audits; metrics on :9100)
export KWEGO_PAYOUT_CURRENCIES=GBP:2
export KWEGO_PROVIDERS=reference
make provision   # opens the platform ledger accounts; the worker refuses to start without them
export KWEGO_PROVIDER_REFERENCE_BASE_URL=http://127.0.0.1:9090
export KWEGO_PROVIDER_REFERENCE_ALLOW_INSECURE=true   # sandbox only; https is otherwise required
export KWEGO_PROVIDER_REFERENCE_KEY_ID=kwego
export KWEGO_PROVIDER_REFERENCE_SECRET=local-only-secret-0123456789
export KWEGO_PROVIDER_REFERENCE_WEBHOOK_SECRETS=local-only-secret-0123456789
go run ./cmd/worker
```

`go run ./cmd/api` serves `/healthz`, `/readyz` and `POST /webhooks/payouts/{provider}`. The best end-to-end example is `internal/bootstrap/e2e_test.go`: real Postgres, real ledger, HTTP provider against the sandbox, a signed webhook and the audit job. Read it once. `internal/bootstrap/core_test.go` shows the identity-side contexts gating a payout: staff with a second factor, four-eyes control changes, KYC and the eligibility chain.

Sandbox misbehaviours are driven by the destination account number: `REJECT*`, `SERVER5XX`, `SLOW`, `GARBAGE`, `NOREF`, `REDIRECT`, `HUGE`. Use them to prove your dialect fails safe.

## The map

```
cmd/            api · worker · migrate · sandbox · provision · staffadmin   (thin: wiring only)
internal/
  bootstrap/    composition root: env config, provider catalog, port wiring
  platform/     shared kernel: money, clock, problem, metrics, jobs, pgtest, crypto, ratelimit, outbox
  identity/     parties, credentials (Argon2id), sessions, verification
  staff/        staff principals: password + TOTP, short sessions, role permissions
  approval/     generic four-eyes change requests
  controls/     typed runtime switches and limits, audited, rollback
  compliance/   KYC cases, sealed personal data, tier and access flag
  eligibility/  the one policy chain (Action -> checks), audited decisions
  ledger/       double-entry ledger (domain · app · adapters/postgres)
  payout/
    domain/     Payout state machine, Resolution (four-eyes)    pure Go
    app/        use cases and PORTS (interfaces)                 no I/O
    adapters/   ledger · postgres · provider · webhook · schedule
    *test/      contract suites every adapter and fake must pass
db/migrations/  forward-only SQL, embedded, applied by cmd/migrate
test/arch/      the dependency rule, enforced as a test
```

### The five rules

1. **Dependencies point inward.** `domain` imports nothing of ours except the shared kernel. `app` imports `domain` and ports. Adapters implement ports. `test/arch` fails the build otherwise. Do not loosen it; restructure.
2. **Contexts talk through `app` only.** Never import another context's `domain` or `adapters`.
3. **Money is `money.Money`** (int64 minor units plus currency). No floats, ever. Fees are a separate amount: the provider receives `Amount`, the wallet pays `Amount + Fee`.
4. **Reserve first, call the provider outside any transaction, record the outcome after.** The payout claim pattern in `app/service.go` does this; reuse it, never reinvent it.
5. **Uncertain is not failed.** Timeouts, 5xx, odd bodies and unknown statuses mean _Unknown_. Unknown payouts are never refunded automatically; only provider evidence or a four-eyes staff decision ends them.

### Payout lifecycle

`requested → reserving → reserved → submitting → submitted → settled` Failures: `failed → reversed`, `rejected`, `released`, and `uncertain` (stays until evidence or staff resolution). If the customer's wallet cannot accept a returned amount, funds go to suspense (`ReturnRoute`) instead of being lost.

## How to write new code

Work inside-out. Each step is small and has a check.

| #   | Step                                                                           | Where                | Proof                                        |
| --- | ------------------------------------------------------------------------------ | -------------------- | -------------------------------------------- |
| 1   | Does it need to exist? Is it already here?                                     | search first         | none                                         |
| 2   | Model rules as types and methods; constructors reject illegal states           | `domain/`            | table tests, no mocks                        |
| 3   | Use case + the port(s) it needs                                                | `app/`               | tests with in-memory fakes                   |
| 4   | Port contract suite; the fake must pass it                                     | `<ctx>/*test/`       | same suite, fake and real                    |
| 5   | Real adapter (pgx, HTTP)                                                       | `adapters/`          | contract suite on real Postgres via `pgtest` |
| 6   | Put every invariant that fits in the database too (`CHECK`, `UNIQUE`, trigger) | `db/migrations/`     | test that tampering is refused               |
| 7   | Wire it                                                                        | `internal/bootstrap` | `e2e_test.go`                                |
| 8   | Prove the tests bite: break the code on purpose, see a test fail               | local                | mutation check                               |
| 9   | Review                                                                         | `/code-review high`  | clean                                        |

Migrations are forward-only and numbered; never edit one that has been applied. Anything that moves money, touches auth, webhooks, idempotency or PII follows `CLAUDE.md` in full: lock or conditional update, tests for stale state, wrong owner, balance changed mid-flow and duplicate or concurrent calls.

## Add a provider

A provider integration is a **dialect**: pure functions that turn our request into that provider's HTTP call and turn its reply into one of our outcomes. `reference.go` is the worked example.

**0. Prerequisites (do not skip).** Written provider docs; sandbox credentials supplied by the owner (never invent or fetch them); confirmation from the provider that a repeated request with the same reference is idempotent; the webhook signature scheme.

**1. Copy the dialect.** `cp reference.go <name>.go` in the same package. Rename the type.

**2. Fill in four functions** (and `ParseEvent` for webhooks):

| Function      | Job                                                                                                                              | Safe default                                                                                        |
| ------------- | -------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| `SubmitCall`  | Build method, path, JSON body. Send `ClaimKey` as the provider's reference. Amount as a decimal _string_ from `Amount.String()`. | return a non-detailed error (never include the payload)                                             |
| `ParseSubmit` | `Accepted` only on explicit success **with a provider id**; `Rejected` only on explicit, definitive refusal                      | anything else: zero value, which means **Unknown**                                                  |
| `LookupCall`  | Fetch status by our reference                                                                                                    |                                                                                                     |
| `ParseLookup` | pending / settled / failed / not-found                                                                                           | non-200, malformed, unknown status word: zero value. A 404 is _not_ proof the payout never happened |
| `ParseEvent`  | Webhook body to `app.ProviderEvent` (reference, status, provider id, code)                                                       | unknown status: return an error, so it is acknowledged but ignored                                  |

The one mistake that loses money: mapping an ambiguous reply to `Rejected` or `failed`. When in doubt, return Unknown.

**3. Auth.** If the provider uses HMAC like `HMACAuth`, nothing to write. Otherwise implement `Authenticator` (headers only, no logging of secrets). Webhook verification (`v1=hex HMAC` over `timestamp.body`, five-minute window, multiple secrets for rotation) lives in `WebhookVerifier`; if the provider signs differently, add a verifier next to it with its own tests.

**4. Register it.** One line in `catalog` in `internal/bootstrap/config.go`: `"acme": {httpprovider.Acme{}, httpprovider.Acme{}}`. Environment names follow the provider name: `KWEGO_PROVIDER_ACME_BASE_URL`, `_KEY_ID`, `_SECRET`, `_WEBHOOK_SECRETS`. Add the names (no values) to `.env.example`. Secrets must be at least 16 characters; https is required.

**5. Prove it.** In `httpprovider_test.go` run the contract against your dialect:

```go
providertest.Run(t, func(t *testing.T) app.PayoutProvider { return client(t, yourSandbox(t)) })
```

It checks idempotent submit, unknown-never-failed, lookup mapping, settlement and failure. Add your own table tests for every status code and body variant in the provider's docs, including garbage. Then run against the provider's real sandbox **only with credentials the owner has supplied**, and confirm the claim-key idempotency claim from step 0 with a duplicate submit.

**6. Verify the security checklist.**

- [ ] https only; no redirects followed; response size capped (the client does this; do not bypass it)
- [ ] reference sent to the provider is `ClaimKey` (server-generated), never a per-retry UUID or client input
- [ ] unknown or missing fields produce Unknown, not Rejected
- [ ] no PII, account numbers or secrets in errors or logs
- [ ] webhook: signature checked before parsing; old timestamps refused; provider identity comes from the endpoint, not the body
- [ ] late, duplicate or out-of-order events cannot resurrect a failed or reversed payout (the domain enforces it; add a test through your event path)
- [ ] provider ships **disabled**: absent from `KWEGO_PROVIDERS` until the owner enables it

**7. Open the PR** with the evidence below. Do not enable it in any shared environment yourself.

## Testing guide

```sh
make unit      # no database; fast
make test      # full suite with -race (needs make db-up)
make check     # everything CI runs
```

Pattern per layer: pure domain tests → use cases with fakes → real adapter through `pgtest` (one throwaway database per test). A fake and its real adapter pass the _same_ contract suite (`providertest`, `repotest`, `ledgertest`, `resolutiontest`). Concurrency tests for anything that moves money.

## Operations in one minute

The worker runs two jobs: **sweep** (resume stuck payouts, look up open ones with backoff, finish ledger work, apply approved staff resolutions) and **audit** (re-derives what the ledger _should_ contain from each payout and compares it with what was actually posted). Alert on `payout_stuck_uncertain`, `payout_parked`, `payout_audit_discrepancies`, a stale `job_last_success_timestamp_seconds`, and sweep errors. Full table and runbooks: `docs/operations.md`.

## Troubleshooting

| Symptom                            | Cause                                                                                    |
| ---------------------------------- | ---------------------------------------------------------------------------------------- |
| Tests skip or fail to connect      | `make db-up`; `KWEGO_TEST_DSN` is set by the Makefile                                    |
| `test/arch` fails                  | You imported across a layer or context boundary; move the code, don't edit the test      |
| Worker exits "missing platform account" / `/readyz` 503 | Run `make provision` (needs `KWEGO_PAYOUT_CURRENCIES`) |
| `config: ... is required` at start | See `.env.example`; secrets must be 16+ characters                                       |
| Provider refused at start          | https required; `ALLOW_INSECURE` is for the local sandbox only                           |
| Payout stays `uncertain`           | By design; check the provider, then a staff resolution (four-eyes)                       |
| Webhook returns 401                | Bad or expired signature (5-minute window) or wrong secret                               |
| `no quote`/`not wired` errors      | Quotes, beneficiaries and eligibility contexts do not exist yet; those ports fail closed |

## Before you open a PR

Run `make check`, `git diff --check`, and a secret scan. Run `/code-review high` on the diff and fix every confirmed finding. In the PR description give real evidence: test counts per suite, lint, staticcheck, govulncheck, diff check, secret scan, not "all green". Commit messages and PR text carry no tool attribution lines.

## Not built yet (be honest in your PR if you depend on these)

The current list is section 1.3 of [`docs/plan/implementation-plan.md`](docs/plan/implementation-plan.md). In short: pricing, beneficiaries, transfers, statements and the notification context; Nuvion and Flutterwave adapters; customer endpoints that move money; the webhook inbox in use; the staff API; the legacy import.

---
