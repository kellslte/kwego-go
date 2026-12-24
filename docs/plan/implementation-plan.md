# KweGo Go platform: implementation plan

**Status:** current. Revised 2026-12-24 against `develop` at `5a37e47`.
**Specification:** [`docs/spec/platform-spec.md`](../spec/platform-spec.md). Phase names M0–M8 are the ones ADR 0011 uses.
**Update this file** in the same pull request that finishes a task: tick it, and add the commit or PR. A phase is done only when its exit criteria are met, with evidence.

There are no durations. They depend on team size and the owner's decisions (ADR 0002 decision 10); estimate each phase when it starts.

---

## 1. Where we are

### 1.1 Built and merged on `develop`

The 9 December plan's phases 0 to 4 (groundwork, kernel, ledger, identity and policy, first vertical slice) are built in code. Phase 5 (payouts) has its core but no real provider.

| Area | What exists | Evidence |
|---|---|---|
| Kernel | `platform/{money, clock, id, crypto, problem, httpx, logging, metrics, outbox, jobs, ratelimit, pgtest}`; graceful shutdown; structured daily logs | ADR 0001, 0003 |
| Ledger | Double-entry, append-only, deferred balance check, balance floor, journal idempotency with request hash; `VerifyBalances` and its `ledger_verify` worker job | ADR 0001; migrations 0002–0003 |
| Payout | State machine with `reserving`, fenced claims, uncertain as a state, lookups with backoff, suspense parking, four-eyes resolutions, `payout_audit`; `httpprovider` kit, fake provider, contract suite, sandbox binary | ADR 0004, 0005; migrations 0004–0007 |
| Identity | Parties, Argon2id, sessions with refresh rotation and reuse detection, email/phone challenges, outbox relay for email and SMS | ADR 0006, 0008, 0010; migrations 0008–0009 |
| Staff, approval, controls, eligibility | Staff with second factor; four-eyes requests; typed audited controls; one policy chain with a test that every action has a rule | ADR 0007; migrations 0010–0012, 0014 |
| Compliance | KYC tiers 0–2, Dojah and Didit behind a router, hosted sessions, screening, standing, idempotent submission, Nigerian structured address | ADR 0006–0008; migrations 0013, 0015, 0016, 0019 |
| Funding | Clear Junction GBP/EUR receiving accounts, pay-in follow and credit, refunds, pilot list, fail-closed readiness, reconciliation that records differences and never moves money | ADR 0009; migrations 0017–0018 |
| Customer API | Sign-up, sign-in, refresh, logout, reset, `/me`, phone verification, KYC, funding accounts; OpenAPI 3.1 contract | ADR 0010; `api/openapi.yaml` |
| Providers | SMTP, Twilio, Dojah, Didit, Clear Junction adapters (inside their contexts) | ADR 0008, 0009 |
| Quality gates | Architecture test; CI runs gofmt, vet, `go test -race` with PostgreSQL 18, govulncheck, golangci-lint | `.github/workflows/ci.yml` |
| Size | 177 Go files, about 31,000 lines; 397 test functions; 19 migrations | measured 2026-12-24 |

### 1.2 Last validation (2026-12-24)

On the structured-address branch before it merged: 478 tests passed with PostgreSQL, none skipped; gofmt, vet, golangci-lint (v2.16.0), staticcheck and govulncheck clean on Go 1.27.5. CI on `develop` at `5a37e47` is green.

### 1.3 Not built yet

- Contexts: `pricing`, `beneficiary`, `transfer`, `statement`, `notification` (as its own context), `migration`.
- Vendor payout adapters: Nuvion, Flutterwave; Nuvion funding; Flinks.
- Customer endpoints for wallets, statements, beneficiaries, quotes, payouts and transfers.
- `internal/providers/` with typed wire structs, decoders, fixtures and dossiers (ADR 0012).
- Webhook inbox in use, central idempotency, migration checksums, shared rate limits, OpenTelemetry, staff API and back office.
- `cmd/legacyimport`, `cmd/parity`, and the Laravel fences.

### 1.4 Open issues

| Issue | Where | Planned in |
|---|---|---|
| ADRs 0001, 0004, 0011 and 0012 are `proposed` | `docs/adr/` | M0 (owner decision) |
| `main` is behind `develop` and still pins Go 1.27.4, so its CI is red | branch `main` | needs the owner's approval to merge |
| Notifier delivery is at least once: a vendor that accepts a message and then loses the record can get a second send | `identity/adapters/notify` | accepted and documented; revisit with the notification context (M2) |
| Redaction is a backstop: call sites must still log ids and codes | `platform/logging` | ongoing review |
| Migration checksums, shared rate limits, `jsonstrict`, OpenTelemetry, provider packages not started | `cmd/migrate`, `platform/*`, `internal/providers` | M1 |

### 1.5 Fixed on `fix/plan-known-issues` (2026-12-24)

- Customer routes are under `/v1` in the handlers, the OpenAPI server and the `Location` header; ADR 0010 notes the change.
- `httpx.ReadJSON` returns 413 for oversized trailing data (tested).
- Redacting layer in both log formats, with a test for keys and whole groups.
- `ledger_verify` job: runs `VerifyBalances` each audit interval, sets `ledger_balance_discrepancies`, fails on any difference, never clears the alert on an error (tested). Runbook in `docs/operations.md`.
- Notifier retries recording a delivered message within its lease, and a test covers a blip; the remaining at-least-once window is documented.
- Payout and compliance `app` services split into one file per use case; the split was checked to keep every line in order.
- Migration `0020` drops the unused `platform.idempotency_keys` and `platform.webhook_inbox` tables.
- `AGENTS.md` now states the public remote and the branch flow, instead of "no remote".

---|---|---|
| Built API routes are not under `/v1` | `api/openapi.yaml`, handlers | M1 |
| No redaction layer in the logger; safety depends on call sites | `platform/logging` | M1 |
| `httpx.ReadJSON` answers 400 instead of 413 for an oversized body that starts with valid JSON | `platform/httpx` | M1 |
| Notifier can send a message twice if the vendor accepts it and recording it as done fails | `identity/adapters/notify` | M2 (notification context) |
| `VerifyBalances` exists but no job runs it | `ledger` | M1 |
| `platform.webhook_inbox` and `platform.idempotency_keys` exist but are unused | migrations 0001 | M1 |
| `payout/app/service.go` 1,012 lines, `compliance/app/service.go` 767 lines | P5 | M1 |
| `main` is behind `develop` and still pins Go 1.27.4, so its CI is red | branch `main` | next release merge |
| AGENTS.md still says the repository has no remote | `AGENTS.md` | owner to update the access rules |
| ADRs 0001, 0004, 0011, 0012 are `proposed` | `docs/adr/` | M0 |

---

## 2. Phases at a glance

| Phase | Outcome | Depends on | Status |
|---|---|---|---|
| M0 Decisions | Owner answers ADR 0002 decisions 1, 2, 8 and C-1 to C-6; proposed ADRs accepted | — | **open**: all decisions unanswered |
| M1 Foundations hardening | Provider packages, decoding rules, inbox, idempotency, checksums, shared rate limits, tracing, CI additions, service splits | none (can start now) | **next** |
| M2 Missing contexts | Pricing, beneficiary, transfer, statement, notification; customer money endpoints on a fake rail | M1 provider and binding work; C-2 for scope | not started |
| M3 Nuvion and Flutterwave | CAD→NGN remittance and CAD funding end to end in the sandbox; both adapters "ported" | M1, M2; C-3 | not started |
| M4 S1: staff on production | Real money, low value, full cycle; three-way control | M3; ADR-8, ADR-9, C-1, C-4 | not started |
| M5 S2: new customers | Sign-ups on Go; mobile routing live | M4; C-6 | not started |
| M6 Import rehearsals | `cmd/legacyimport` against a replica into staging | M2 (all contexts a cohort needs), M1 schemas; ADR-1, ADR-2 | not started |
| M7 S3: cohorts | Existing customers move in cohorts | M5, M6; C-5 | not started |
| M8 S4: retire Laravel | Laravel read-only, then off | M7 | not started |

M1 and M0 run in parallel: M1 needs no decision. Inside M2, beneficiary and pricing come first because payouts depend on them; transfer, statement and notification can run alongside. M6 rehearsal tooling can start once M2's contexts exist, alongside M3–M5.

---

## 3. Phase detail

### M0. Decisions

**Goal:** the decisions that block later phases are made and recorded.

- [ ] ADR 0002 decision 1 (scope: what to drop), with production usage data.
- [ ] ADR 0002 decision 2 (agents and merchants).
- [ ] ADR 0002 decision 8 (hosting and secret manager).
- [ ] ADR 0002 decision 9 (jurisdictions and retention), confirmed by compliance.
- [ ] ADR 0011 decisions C-1 to C-6.
- [ ] Flinks in scope for CAD funding, and the push notification provider.
- [ ] Accept or amend ADRs 0001, 0004, 0011, 0012 (all `proposed`).
- [ ] Team size and sequencing (decision 10), so phases can be estimated.

**Exit:** each answer recorded as an ADR or an ADR status change.

### M1. Foundations hardening

**Goal:** the rules from the migration audit are code before Nuvion is written; the gaps found in review are closed. Behaviour of existing features does not change; existing tests are the check.

**1. Provider packages (ADR 0012)**
- [ ] `platform/jsonstrict`: refuse duplicate JSON keys at token level; use it in every provider decoder and in `httpx.ReadJSON`.
- [ ] Move Clear Junction to `internal/providers/clearjunction` (`client`, `wire`, `decode`, `webhook`, `testdata`, `DOSSIER.md`); `funding/adapters/clearjunction` becomes the translator.
- [ ] Move Didit and Dojah to `internal/providers/{didit,dojah}`; compliance keeps translators.
- [ ] Move Twilio to `internal/providers/twilio`.
- [ ] Replace every `map[string]any` request body with `wire.go` structs.
- [ ] Fixtures for every decode path that exists today, each with `meta.json` and source.
- [ ] Arch test: `providers/*` import no context; only `*/adapters/*` import `providers/*`; `*/adapters/api` imports no money-moving provider (P1); no map literals or map unmarshalling in `providers/*`; no floats in `providers/*`, `domain`, `app`; each provider package has `decode_test.go` reading `testdata/`.

**2. Platform**
- [ ] `platform/binding`: versioned canonical encoding of named fields, hashed with a stated algorithm (P4); CI grep for `sha256.Sum256` outside `binding` and `crypto`.
- [ ] `platform/inbox`: verify → store → dispatch, with its own table created with its first consumer (the unused `platform.webhook_inbox` was dropped in migration 0020). Redact personal data before storage.
- [x] Idempotency: keys stay on the records they create; the unused `platform.idempotency_keys` was dropped in migration 0020. A shared helper is added only when a third context needs it.
- [ ] `cmd/migrate`: store a SHA-256 per applied file; refuse to run if an applied file changed. Test it.
- [ ] `platform/ratelimit`: counters in PostgreSQL so several API instances share limits (ADR 0010); keep the fixed-window semantics and `Retry-After`.
- [x] `platform/logging`: a redacting layer for sensitive keys (tokens, passwords, account numbers, national ids, contact details), tested in both formats.
- [x] `httpx.ReadJSON`: answers 413 for a body over the limit even when it starts with valid JSON.
- [ ] OpenTelemetry traces across api → outbox → worker → provider; accept and propagate `traceparent`.

**3. Ledger and operations**
- [x] A `ledger_verify` job that runs `VerifyBalances` and a metric and alert for any difference; runbook in `docs/operations.md`.

**4. Structure**
- [x] Split `payout/app/service.go` into one file per use case (P5).
- [x] Split `compliance/app/service.go` likewise.
- [ ] Arch test P3: only `<ctx>/adapters/postgres` names `<ctx>.` tables.
- [ ] `migration` and `legacy` schemas (empty tables for cohorts, wallet ownership, legacy ids, quarantine).

**5. API**
- [x] Move the built routes under `/v1` in handlers and `api/openapi.yaml`; no unversioned aliases.
- [ ] Spectral lint of `api/openapi.yaml`; `kin-openapi` contract tests that fail when a handler drifts from the contract.

**6. CI**
- [ ] Add `staticcheck`, `gitleaks`, migrations from an empty database, OpenAPI lint, and a large-file report.
- [ ] Keep the run under ten minutes.

**Exit:** `make check` and CI green with the additions; arch tests cover P1, P3 and the provider rules; the four providers live in `internal/providers` with fixtures and dossiers; no behaviour change in existing tests.

### M2. Missing contexts

**Goal:** everything a new customer needs exists in Go, running against fake rails.

**0. Before writing code**
- [ ] Decide `sqlc` now (threshold in platform spec §11) and record it in an ADR.
- [ ] Behaviour inventory from Laravel for beneficiaries, quotes and fees, transfers and statements; keep, change or drop for each rule, signed off (platform spec §16.4).

**1. Beneficiary** (platform spec §9.7)
- [ ] Domain: versioned aggregate, typed rail details, archive rules, bank name from bank code.
- [ ] Postgres schema with constraints (one owner table, version, archived not payable).
- [ ] Provider bindings with lease-and-recover state.
- [ ] Endpoints and OpenAPI; field requirements per currency and country.
- [ ] Tests: wrong owner, edit invalidates binding, archive with an open payout refused, concurrent edits.

**2. Pricing** (platform spec §9.8)
- [ ] Exact rate type and `Money × Rate` with explicit rounding in `platform/money`, with property tests.
- [ ] `Quote`, `FeeSchedule`, `ProviderAgreement` with effective dates and four-eyes approval.
- [ ] `POST /v1/quotes`; quote bound to beneficiary version and agreement.
- [ ] Eligibility "provider ready" requires an active agreement (P7).
- [ ] Parity cases recorded from Laravel quotes and fees; `cmd/parity` first version.
- [ ] Tests: expired quote, other party's quote, stale beneficiary binding, agreement out of its dates.

**3. Payout for customers**
- [ ] `POST /v1/payouts` (quote id + beneficiary id), `GET /v1/payouts/{id}`.
- [ ] Transaction PIN step-up through eligibility.
- [ ] Tests: duplicate key, two payouts racing one balance, binding changed between quote and request.

**4. Transfer** (platform spec §9.9)
- [ ] One journal per transfer; action `transfer` in the policy table; endpoint; concurrency and wrong-owner tests.

**5. Statement** (platform spec §9.10)
- [ ] `GET /v1/wallets`, `GET /v1/wallets/{id}/statement`; cursor pagination; reads entries joined to business objects.

**6. Notification** (platform spec §9.11)
- [ ] Move the relay out of `identity/adapters/notify`; templates for money events; push adapter once the provider is chosen.
- [x] Duplicate-send window: recording a delivery is retried within the lease; the remaining at-least-once window is documented in `identity/adapters/notify`.

**7. Controls**
- [ ] `controls.corridors` with the R13 rules; per-corridor and per-tier limits in eligibility.

**Exit:** domain and use-case tests for every new context; invariants each one touches listed in its PR; a full journey (sign-up → KYC → fund → quote → payout on the fake rail → statement) passes in `test/e2e`.

### M3. Nuvion and Flutterwave

**Goal:** CAD→NGN remittance and CAD funding work end to end in the providers' sandboxes.

**1. Nuvion**
- [ ] Fixture corpus first: one redacted fixture per response shape that Laravel's `NuvionOutflowLookup`, `NuvionClient` and reconciliation services were fixed for since October (read in the Laravel repo; reference only).
- [ ] `internal/providers/nuvion` with dossier, including the contradictions between Nuvion's own documents.
- [ ] Translators: `payout/adapters/nuvion` (NIP, CAD rails), `funding/adapters/nuvion` (funding sessions, Interac), `beneficiary` counterparties with recover by reference, `pricing` FX quotes.
- [ ] Sandbox verification of idempotency per endpoint, recorded in the dossier.

**2. Flutterwave v3**
- [ ] `internal/providers/flutterwave` with dossier.
- [ ] Translators: `payout/adapters/flutterwave` (NGN), beneficiary account resolve and name check (24-hour evidence window).

**3. Payout refinements**
- [ ] `failed_unconfirmed` state and corroboration before reversal (R12); migration with the new state in the `CHECK`.
- [ ] Interac security answers as encrypted write-only secrets, deleted at terminal state.

**4. Clear Junction**
- [ ] Sandbox confirmation and one reconciliation cycle (ADR 0009).

**5. Operations**
- [ ] Reconciliation job and alert per new provider; unknown-outcome rate per endpoint in metrics and `docs/operations.md`.

**6. Flinks** (only if in scope after M0)
- [ ] `internal/providers/flinks` and `funding/adapters/flinks`.

**Exit:** both Nuvion and Flutterwave meet the "ported" definition (platform spec §10.4); a CAD→NGN payout and a CAD funding session complete in the sandboxes; parity differences for quotes and fees are all recorded changes.

### M4. S1: staff accounts on production

**Goal:** real money, low value, a full cycle, with staff and test parties only.

- [ ] Hosting, secret manager, least-privilege database roles per binary, point-in-time recovery and a recorded restore drill (ADR-8).
- [ ] Staff API (`api/staff.yaml`) and the back office for approvals, resolutions, controls, compliance review and reconciliation differences (ADR-6; CLAUDE.md UI rules apply).
- [ ] Go's own provider accounts where the provider allows it; `KG-` prefixes everywhere else.
- [ ] Webhook front door live for each ported provider, with legacy forwarding verified per provider (ADR 0011).
- [ ] Nightly three-way control per currency: Go ledger + legacy balances against the provider balance; alert on any difference.
- [ ] Laravel sign-in and wallet fences built and tested in the Laravel repository (C-4), not yet used.

**Exit:** one full reconciliation cycle with no unexplained difference; three-way control running.

### M5. S2: new customers

**Goal:** every new sign-up is on Go.

- [ ] `POST /v1/session/route`, rate-limited, same answer shape for unknown identifiers.
- [ ] Mobile app client generated from `api/openapi.yaml`; device binding.
- [ ] Laravel freeze policy in force (C-6).
- [ ] On-call runbooks for every alert in `docs/operations.md`.

**Exit:** N weeks (owner sets N) with no Sev-1 incident and no unexplained reconciliation difference; mobile routing live.

### M6. Legacy import rehearsals

**Goal:** the import is boring before it touches a real customer.

- [ ] `cmd/legacyimport` and `migration/adapters/legacy` (the only MySQL importers, read-only replica credentials; arch test enforces it).
- [ ] Identity import: one party per verified person, bcrypt hashes marked legacy and re-hashed at first sign-in, PIN handling decided from how Laravel stores PINs.
- [ ] KYC verdict import at the same or a lower tier, no raw documents.
- [ ] Beneficiary import from one authoritative representation; disagreements quarantined.
- [ ] Provider bindings: IBANs and virtual accounts, Nuvion entities, accounts and active counterparties.
- [ ] `legacy.transactions` archive and statement read-through.
- [ ] Quarantine review screen in the back office.
- [ ] Cut-over procedure (platform spec §17.3) scripted with four-eyes approval and the log written to `docs/migration/`.
- [ ] Shadow reads for S3 candidates: quotes, fees and eligibility computed by Go alongside Laravel, differences logged.

**Exit:** two consecutive full rehearsals from a production replica into staging with no unexplained difference; quarantine reviewed.

### M7. S3: cohorts

- [ ] Cohort selection from production usage: every capability a member used recently exists in Go.
- [ ] Minimum app version set and enforced (C-5).
- [ ] Per cohort: cut-over, verification (step 8), log in `docs/migration/`.

**Exit:** each cohort passes step 8 and its log is written.

### M8. S4: retire Laravel

- [ ] Laravel read-only; final dump archived and verified against `legacy`.
- [ ] All provider webhooks on Go.
- [ ] Legacy credentials rotated and revoked; Laravel switched off.

**Exit:** archive verified; webhooks all on Go; legacy credentials revoked.

---

## 4. How work is done in every phase

- One branch per task (`feature/`, `fix/`, `security/`, `ci/`, `test/` prefixes), a pull request to `develop`, CI green (AGENTS.md).
- Before sign-off: gofmt, vet, golangci-lint, staticcheck, govulncheck, `go test -race` with PostgreSQL, `git diff --check`, a secret scan, and `/code-review high` for anything touching money, auth, webhooks, idempotency, KYC or providers, until it comes back clean (CLAUDE.md). Validation evidence goes in the PR description.
- Money changes name the invariants they touch and add the tests in platform spec §16.2.
- A pull request that finishes a task ticks it here; one that changes a decision updates the ADR; one that changes provider decoding updates the dossier.

## 5. Risks

| Risk | Mitigation |
|---|---|
| Laravel keeps changing faster than Go catches up | C-6 freeze from M5; port decisions (R10–R14), not code |
| A missed Laravel money path touches a migrated wallet | Two fences at shared choke points; drain to zero; three-way control |
| Webhook forwarding breaks Laravel's verification | Check per provider before switching; keep that provider on Laravel until its last legacy customer moves |
| Reference collision on shared provider accounts | Separate accounts where possible; `KG-` prefixes; unknown owner held |
| Balance mismatch at cut-over | Reconcile before creating in Go; quarantine; opening journal equals drain |
| Hidden behaviour customers rely on | Behaviour inventory with keep/change/drop sign-off; parity replays |
| Large service files grow back | P5 report in CI; one use case per file |
| Two systems live indefinitely | Exit criteria per phase; S4 is a scheduled deliverable |
| Decisions stay open (all ten open since 9 December) | M1 needs none; M2 needs only C-2 for scope; flag each blocked task to the owner |
| Regulatory continuity of KYC evidence | Import verdicts with provider references; never weaken an approval; compliance signs each cohort |
