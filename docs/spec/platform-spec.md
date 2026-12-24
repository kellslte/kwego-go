# KweGo Go platform: specification

**Status:** current. This is the one specification for the Go platform. It replaces, for day-to-day use, the 9 December platform spec (v1) and the 23 December migration spec (v2). Those originals, and the 9 December audit of the Laravel application, are confidential and are not kept in this public repository; this spec carries everything from them that the code needs.
**Last revised:** 2026-12-24, against `develop` at `5a37e47`.
**Plan:** [`docs/plan/implementation-plan.md`](../plan/implementation-plan.md) says what is built, in what order the rest is built, and the exit criteria for each phase.

**How this document relates to the others**

| Document | Role | Wins when they disagree? |
|---|---|---|
| [`docs/adr/`](../adr/) | Decisions taken, with their context | Yes, for the decision it records |
| [`docs/invariants.md`](../invariants.md) | The charter every money feature keeps | Yes |
| This spec | How the system is shaped and how each context behaves | Over the original specs |
| [`docs/api-conventions.md`](../api-conventions.md), [`api/openapi.yaml`](../../api/openapi.yaml) | The HTTP contract | Yes, for wire shapes |
| [`docs/operations.md`](../operations.md) | Alerts, runbooks, provisioning | Yes, for operations |
| `internal/providers/<name>/DOSSIER.md` (from phase M1) | What one provider actually does | Yes, for provider behaviour |

The Laravel application (`kwego-web`) is a **reference only**: it is read to learn rules and provider behaviour, never changed from here except for the migration fences in §17, and never a source of code.

Citations: `W1`–`W20` (what the Laravel application got wrong) and `R1`–`R14` (what it got right) are findings of the audit and spec v2 Part A; `v1 §n` and `v2 §Xn` are sections of the original specs. Each citation here is summarised where it is used, so the originals are not needed to follow this document.

**Section numbers in older text.** A bare "spec §n" in code comments, migrations, AGENTS.md, CLAUDE.md, `docs/api-conventions.md` and ADRs 0001–0010 means **spec v1** numbering. The v1 sections those comments cite map to this spec as follows: v1 §4 → §4; §5 → §5; §6 → §6; §7 → §7; §8.2 → §8.4; §8.3 → §8.2; §8.5 → §8.5; §9 → §10; §10 → §11; §11 → §13; §12 → §12 and §9.1; §14 → §16. New text cites this document as "platform spec §n".

---

## Contents

1. Goals and scope
2. Principles
3. Architecture
4. Domain language and bounded contexts
5. Money, rates and rounding
6. The ledger
7. Policy: eligibility, controls, approval
8. Application patterns
9. Context specifications
10. Providers
11. PostgreSQL design
12. HTTP API
13. Configuration, secrets and personal data
14. Security
15. Observability and operations
16. Testing and CI
17. Migration from the Laravel application
18. Open decisions
- Appendix A. Laravel to Go mapping
- Appendix B. Glossary of reference prefixes

---

## 1. Goals and scope

**Goal.** Replace the Laravel application with a Go and PostgreSQL platform whose structure makes the money rules hard to break: one ledger, one money type, one policy chain, one party model, providers behind ports (audit §8). Customers move to it whole, new customers first (ADR 0011).

**In scope for new customers on day one (stage S2; decision C-2, proposed):**

| Capability | Context(s) | Provider |
|---|---|---|
| Sign-up, sign-in, email and phone verification | identity | SMTP, Twilio |
| KYC tiers 0–2, screening | compliance | Dojah (NG), Didit (elsewhere) |
| GBP/EUR receiving accounts and pay-ins | funding | Clear Junction |
| CAD funding (funding sessions, Interac; bank verification) | funding | Nuvion; Flinks if in scope |
| CAD→NGN remittance | pricing, beneficiary, payout | Nuvion (NIP) |
| NGN payouts and account-name check | payout, beneficiary | Flutterwave v3 |
| Wallet-to-wallet transfer | transfer, ledger | none |
| Statements and transaction history | statement | none |
| Email, SMS and push notifications | notification | SMTP, Twilio, push provider (to choose) |

**Out of scope until the owner decides otherwise (ADR 0002):** virtual cards, bills and airtime, gift cards, crypto, marketplace and trades, payment links, CMS, blog, chat, agent and merchant accounts, every dormant legacy gateway. Perfect Money is not to be used (owner, 2026-12-10).

**Non-goals.** Reproducing the Laravel feature surface; porting Laravel tests; a web portal before the mobile app (decision 5).

---

## 2. Principles

When two designs conflict, the earlier principle wins (v1 §1).

1. **Money correctness before everything.** A design that makes a wrong balance possible is rejected.
2. **Illegal states are unrepresentable.** A type, a constraint or a state machine, before a comment or a review rule.
3. **The domain depends on nothing.** `domain` and `app` import no framework, driver, HTTP library or provider package.
4. **One way to do each thing.** One money type, one ledger posting routine, one idempotency mechanism, one policy chain, one way to call a provider, one decoder per provider endpoint.
5. **Complexity budget.** No abstraction before its third use. Deliberate shortcuts carry a `ponytail:` comment naming their ceiling and upgrade path.
6. **Fail closed, and say so.** Unknown means no. Missing configuration means not ready.
7. **Uncertain is a state, not an error.** An outcome we do not know is recorded and reconciled, never guessed.
8. **A rule that matters is code.** A test, a type, a constraint or an architecture check; prose only where code cannot hold it, and next to the code it describes (W12, W20).
9. **The framework is replaceable.** Standard library HTTP; no web framework owns the shape (v1 §13).

---

## 3. Architecture

### 3.1 Shape

A **hexagonal modular monolith**: one repository, one PostgreSQL database with one schema per context, built into a few binaries. Microservices, event sourcing, a message broker and an ORM are rejected (v1 §2.3, v2 §B1).

| Binary | Role | Status |
|---|---|---|
| `cmd/api` | Customer API, provider webhooks, health and readiness | built |
| `cmd/worker` | Outbox relay, provider submission, sweeps, audits, reconciliation; metrics on `:9100` | built |
| `cmd/migrate` | Forward-only SQL migrations | built (checksums in M1) |
| `cmd/staffadmin` | Break-glass staff provisioning | built |
| `cmd/provision`, `cmd/sandbox` | Local and sandbox set-up; a fake payout provider | built |
| `cmd/legacyimport` | One-way cohort import from a Laravel read replica (§17) | M6 |
| `cmd/parity` | Replays recorded Laravel inputs against Go and reports differences | M3–M6 |

### 3.2 The dependency rule

```
adapters (HTTP, webhooks, Postgres, provider translators, schedules)
   │ depend on
   ▼
app (use cases, ports defined where consumed)
   │ depend on
   ▼
domain (entities, value objects, state machines)  ──▶  standard library + internal/platform
```

- `domain` imports only the standard library and `internal/platform/*`.
- `app` imports its own `domain`, `platform`, and other contexts only through their public `app` interfaces.
- `adapters` import their own context; never another context's `adapters` or `domain`.
- `internal/providers/*` import only the standard library and `internal/platform/*`; only `internal/<context>/adapters/**` may import them (ADR 0012).
- `internal/bootstrap` wires everything; nothing imports it except `cmd/*`.
- `time.Now`, `math/rand` and `net/http` are banned in `domain` and `app` (`forbidigo`, `test/arch`).
- Enforced by [`test/arch/arch_test.go`](../../test/arch/arch_test.go). It is never loosened to let a change through.

### 3.3 Rules added by the migration audit (v2 §B2)

| # | Rule | Enforced by | Status |
|---|---|---|---|
| P1 | A customer request never calls a money-moving provider: it records intent and reserves; a worker submits (W17) | arch test: `*/adapters/api` may not import a money-moving provider package | holds by construction today; check added in M1 |
| P2 | Every provider response is decoded once, by one function per endpoint, into a typed result or a refusal; unknown or contradictory means hold (W14) | `decode_test.go` + `testdata/` per provider; arch test | M1 |
| P3 | One aggregate, one owning table, one writer; no JSON copy of a column (W15) | arch test: only `<ctx>/adapters/postgres` names `<ctx>` tables | M1 |
| P4 | "Bound to exactly these facts" uses the platform `binding` primitive (W16) | CI grep: no `sha256.Sum256` outside `platform/binding` and `platform/crypto` | M1 |
| P5 | One use case per file; an `app` file over ~300 lines needs a reason | `make check` size report; review | Done 2026-12-24 for payout and compliance services; the size report is still to add (M1) |
| P6 | API fields have one name; a breaking change is a new version (W18) | OpenAPI lint and contract tests | M1 |
| P7 | A provider route executes only with an active provider agreement (W19) | eligibility "provider ready" check reads `pricing.provider_agreements` | M2 |
| P8 | Each provider package carries `DOSSIER.md` and fixtures; provider behaviour is described nowhere else (W20) | review checklist | M1 |
| P9 | A provider that serves several contexts has one client package; each context writes a small translator | folder structure, arch test | M1 |

### 3.4 Repository layout (target)

Built today unless marked ✚ (planned) or † (changes).

```
cmd/            api, worker, migrate†(checksums), staffadmin, provision, sandbox, legacyimport✚, parity✚
internal/
  platform/     money, clock, id, crypto, problem, httpx, logging, metrics, outbox, jobs,
                ratelimit†(PostgreSQL counters), pgtest,
                binding✚, jsonstrict✚, inbox✚ (its own table, designed with its first consumer), idempotency✚ (a request-key check; keys stay on the records they create)
  providers/✚   clearjunction†, didit†, dojah†, twilio† (moved out of contexts), nuvion✚, flutterwave✚, flinks✚
                each: client.go, wire.go, decode.go, webhook.go, testdata/, DOSSIER.md
  ledger/       core
  payout/       core; adapters: postgres, ledger, schedule, webhook, provider/{fake,httpprovider}, api✚, nuvion✚, flutterwave✚
  funding/      core; adapters: postgres, ledger, schedule, webhook, api, clearjunction, nuvion✚, flinks✚
  pricing/✚     core: quotes, fee schedules, rates, provider agreements
  beneficiary/✚ supporting: beneficiaries, verification, provider bindings
  transfer/✚    wallet to wallet, ledger only
  identity/     generic: parties, credentials, sessions, challenges
  compliance/   supporting: KYC cases, screening, standing
  eligibility/  the one policy chain
  controls/     typed switches and limits; corridors✚
  approval/     four-eyes
  staff/        staff principals, second factor
  notification/✚ email, SMS, push from outbox events (moves out of identity/adapters)
  statement/✚   read model over ledger entries and the legacy archive
  migration/✚   cut-over state: cohorts, wallet ownership, legacy id map
  bootstrap/    wiring only
api/            openapi.yaml (customer), staff.yaml✚
db/migrations/  forward-only SQL, one schema per context
test/arch/      dependency rule (+ P1, P3, provider rules ✚); test/e2e✚, test/parity✚
docs/           README, spec/, plan/, adr/, srs/, migration/✚
```

---

## 4. Domain language and bounded contexts

### 4.1 Ubiquitous language

Code, database and engineers use these words. Customer-facing wording is governed by AGENTS.md's terminology table.

| Term | Meaning | Laravel name |
|---|---|---|
| Party | A person or business known to the platform | user, agent, merchant |
| Role | A capability a party holds: `customer` (later `agent`, `merchant`) | three account types |
| Wallet | A customer ledger account in one currency (`customer_wallet`) | `user_wallets` and twins |
| Ledger account | Any account in the double-entry ledger | none |
| Journal | An atomic, balanced set of entries with one idempotency key | none |
| Funding / pay-in | Money arriving from outside | Add Money |
| Payout | Money leaving to an external beneficiary (withdrawal, bank transfer, remittance) | Money Out, Withdraw, Remittance |
| Transfer | Wallet to wallet on the platform | Send Money |
| Quote | A server-priced, time-limited, immutable offer | calculators |
| Beneficiary | A recipient, versioned, with provider bindings | `receipients` |
| Provider | An external service behind a port | gateway |
| Claim | A recorded, unique intent to call a provider once; its key is the provider idempotency reference | `payout_execution_claims` |
| Uncertain | A provider outcome we do not know | unknown |
| Reconciliation | Comparing our records with the provider's; differences are recorded, never auto-corrected for money | many services |
| Control | A typed runtime switch or limit, audited, four-eyes | `basic_settings` |
| Agreement | A reviewed record that a provider route may run, at what fee, under which signed terms | four PHP registries |

### 4.2 Contexts

| Context | Type | Tactical DDD | Schema | Status |
|---|---|---|---|---|
| ledger | core | full | `ledger` | built |
| payout | core | full (state machine) | `payout` | built; no vendor adapter, no customer endpoint yet |
| funding | core | full | `funding` | built for Clear Junction; not enabled in production |
| pricing | core | value objects, policy | `pricing` | M2 |
| beneficiary | supporting | partial (versioned aggregate) | `beneficiary` | M2 |
| transfer | core-lite | transaction script | `transfer` | M2 |
| compliance | supporting, regulated | partial | `compliance` | built |
| eligibility | supporting | rule table | `eligibility` | built |
| controls | supporting | transaction script, audited | `controls` | built |
| approval | supporting | partial | `approval` | built |
| staff | supporting | thin | `staff` | built |
| identity | generic | thin | `identity` | built |
| notification | generic | transaction script | `notification` | M2 (relay exists inside identity) |
| statement | read model | none | `statement` | M2 |
| migration | supporting | transaction script | `migration`, `legacy` | M1 (schemas), M6 (import) |

**Context map**

```
identity ──(party id)──▶ everything
funding ─┐
payout  ─┼─▶ ledger                    (journals only through ledger/app)
transfer ┘
pricing ──▶ payout, transfer           (a quote id is the only money input a command takes)
beneficiary ──▶ pricing, payout        (versioned binding, checked before reserve)
compliance, controls, approval ──▶ eligibility ──▶ every money-moving use case
providers/* ◀── context translators (funding, payout, beneficiary, pricing, compliance, notification)
migration ──▶ identity, compliance, beneficiary, funding, ledger (cut-over only)
statement ◀── ledger entries + legacy archive (read only)
```

---

## 5. Money, rates and rounding

Implemented in [`internal/platform/money`](../../internal/platform/money).

- `money.Money` is an `int64` minor-unit amount plus an ISO 4217 currency with its exponent from `ref.currencies`. Overflow and currency mismatch are errors.
- **No floats anywhere in money:** no `float32`/`float64`, `strconv.ParseFloat` or `math.Round` on amounts. `float` is allowed only in metrics. Lint bans floats in `domain`, `app` and `providers/*` from M1.
- **Parsing** takes a decimal string with the currency's exponent. More decimal places than the currency allows is a validation error, never a round. Provider amounts arrive through `json.Number` or strings (ADR 0012 §3.6).
- **Wire format** is `money.Wire`: `{"amount":"12.34","currency":"GBP"}` with exactly the currency's places.
- **Rates** are exact: an integer numerator and denominator, or a scaled decimal parsed from a string. `Money × Rate` happens in one function in `platform/money` with an **explicit rounding mode** argument; half-even is the default and the mode is part of the fee schedule (§9.8). (M2)
- **Crypto is out of scope**: its precision does not fit `int64` minor units (decision 3).

---

## 6. The ledger

Built: [`internal/ledger`](../../internal/ledger), migrations `0002`, `0003`. ADR 0001.

- **Accounts** have one currency for life and a kind: `customer_wallet`, `provider_clearing`, `payout_in_flight`, `fee_revenue`, `suspense`, `reserve`, `equity_opening`. A `label` separates platform accounts of one kind (one clearing account per provider). `customer_wallet` needs a party; platform accounts have none.
- **Journals** balance to zero per currency (deferred constraint trigger), have at least two entries, a unique idempotency key with a request hash, and a reference to the business object. A repeat of the key returns the original journal; the same key with different legs is an error.
- **Entries and journals are append-only** (triggers reject `UPDATE` and `DELETE`). A correction is a new journal.
- **Balances** are materialised, written only by the posting routine, and protected by `CHECK (balance >= min_balance)`. Minimum is zero for wallets; below zero only for named internal accounts.
- **Posting** (`ledger/app.PostJournal`) is the only code that changes a balance: one transaction; lock all touched balance rows in account-id order; insert journal and entries; update balances; deferred balance check; outbox events; commit.
- **Reading:** `Balance(account)` reads the materialised balance. Statements are a read model over entries (§9.10); no balance snapshot is stored on a transaction.
- **Check:** the `ledger_verify` worker job recomputes every balance from its entries on each `KWEGO_AUDIT_EVERY` pass and sets `ledger_balance_discrepancies`; any difference fails the job and pages (v1 §6.3; `ledger/adapters/schedule`, runbook in `docs/operations.md`).

**Journals per business event**

| Event | Legs (negative = debit) |
|---|---|
| Pay-in credited | `provider_clearing` −, `customer_wallet` + |
| Fee on pay-in | `customer_wallet` −, `fee_revenue` + |
| Unexplained inflow | `provider_clearing` −, `suspense` + |
| Payout reserved | `customer_wallet` −, `payout_in_flight` + |
| Payout settled | `payout_in_flight` −, `provider_clearing` + |
| Pre-submission release, or reversal after a corroborated failure | `payout_in_flight` −, `customer_wallet` + (or `suspense` + when the wallet cannot take it) |
| Transfer | `customer_wallet` A −, `customer_wallet` B + |
| Migration opening balance | `equity_opening` −, `customer_wallet` + (key `migration:<cohort>:<legacy_wallet_id>`) |

---

## 7. Policy: eligibility, controls, approval

Built: [`internal/eligibility`](../../internal/eligibility), [`internal/controls`](../../internal/controls), [`internal/approval`](../../internal/approval), [`internal/staff`](../../internal/staff). ADRs 0006, 0007.

### 7.1 Eligibility

- One ordered chain: account active → email verified → phone verified (when the action or a control requires it) → KYC tier sufficient → compliance standing clear → capability enabled (control) → provider ready → limits.
- Every money-moving use case calls the policy **once, at its start**, with its action. There is no route-level copy of a rule.
- The table `Action → checks` is code, with a test that every action has a rule, so a new action cannot ship without one.
- Actions today: `payout`, `fund_account` (open a receiving account), `fund_credit` (credit money that arrived). **To add:** `transfer` (M2), `quote` and `beneficiary_create` if they need gating (M2), `remittance` limits by corridor (M3).
- An error from any check is a refusal. Decisions are recorded in `eligibility.decisions` with a stable reason code that customers never see raw.
- **Provider ready** (from M2) requires: the provider is configured, its readiness probe passes, and an active `pricing.provider_agreements` row exists for the route (P7).

### 7.2 Controls

- Typed rows (`bool`, `int`), each with an owner, description, default and history; default off for anything that moves money. Changes that affect money need four-eyes approval and can be rolled back.
- Built: `payout.enabled`, `funding.enabled`, `identity.sms_required`, `identity.signup_enabled`.
- **To add (M2–M3):** `controls.corridors`, a closed list of rails, created disabled, enabled with a written reason by four-eyes; two enabled corridors may not disagree on a destination's scheme (R13). Per-corridor and per-tier limits.

### 7.3 Approval and staff

- Staff are separate principals with a second factor. Any staff action that moves money, changes a money control or resolves an uncertain payout is a four-eyes request: proposer and approver differ, both are recorded, the approval expires.
- Payout resolutions (`settled`, `failed`, `release_suspense`) need evidence and a reason, and become `void` if the payout moved on first.

---

## 8. Application patterns

### 8.1 Use cases

One use case per file, named for what the business does (`RequestPayout`, `CreditPayin`). A use case authorises, runs the policy, loads, calls domain methods, saves, writes outbox events and returns. Rules live in the domain. `payout/app/service.go` (1,012 lines) and `compliance/app/service.go` (767) break this and are split in M1 (P5).

### 8.2 Idempotency

- Every state-changing HTTP request needs an `Idempotency-Key` (printable ASCII, at most 255 characters); the router refuses the request without one (`httpx.RequireIdempotencyKey`).
- The key is scoped to the principal. A repeat returns the first result; the same key with a different body is 422. Each context stores the key on the record it creates (for example `compliance.cases` from migration `0019`, and ledger journal keys). The unused `platform.idempotency_keys` table was dropped in migration `0020`; a shared helper in M1 is only worth adding if a third context needs the same check.
- **Provider-facing identities come from server state, never the client:** claim keys and references are derived from the aggregate id and stable across retries. Every reference Go sends to a provider starts `KG-` (ADR 0011).
- The ledger's journal key is a second line of defence against double posting.

### 8.3 Concurrency

- State changes are conditional updates (`WHERE state = $expected` or `version = $v`) and check rows affected; zero rows means someone else won, handled explicitly.
- Multi-row locks are taken in a deterministic order. Multi-account postings go only through `ledger/app`.
- Background work claims rows with `FOR UPDATE SKIP LOCKED` and leases.
- Every new money flow ships a concurrency test: duplicate key, two debits racing one balance, webhook and poll resolving the same item.

### 8.4 The provider claim pattern (v1 §8.2)

1. **Durable intent first**, in one transaction with the reservation.
2. **Claim**: a conditional update to `submitting` with a server-generated claim key, committed.
3. **Call the provider outside any transaction**, with the claim key as its idempotency reference.
4. **Record the outcome** in a new transaction: accepted → `submitted`; rejected for certain → `failed`; anything else → `uncertain`.
5. A failure after the claim never releases the reservation; only reconciliation resolves `uncertain`.

Providers that do not honour an idempotency key on create (Nuvion counterparties and payment details) use **recover by reference** (R11): a leased claim row, `meta.kwego_reference` on create, and after an unknown outcome a list-and-match by reference; inconclusive stays unknown, never a second create.

### 8.5 Outbox and jobs

- Integration events are written to `platform.outbox` in the same transaction as the state change, delivered at least once by the worker; consumers are idempotent. No broker.
- `platform/jobs` runs scheduled jobs with no overlap per job, a timeout per run, panics turned into failures, and a `job_last_success_timestamp_seconds` metric.
- Jobs today: `payout_sweep`, `payout_audit`, `ledger_verify`, `funding_sweep`, `funding_audit`, `funding_reconcile`, `approval_sweep`, `kyc_sweep`, and the notification relay.

### 8.6 Webhooks: the inbox (M1)

`POST /webhooks/<provider>` verifies the signature on the raw bytes, writes the event to an inbox table (unique on provider and event id), and returns quickly. A worker maps each row to a use case. The unused `platform.webhook_inbox` was dropped in migration `0020`; the inbox is created with its first consumer, not before. A webhook is a hint, not evidence: a money decision re-reads the provider (ADR 0009). Payloads are redacted of personal data before they are stored. During migration the inbox also routes events by owner (§17.4). Today the payout and funding webhooks verify and act directly; they move onto the inbox in M1.

---

## 9. Context specifications

### 9.1 Identity (built)

ADRs 0006, 0008, 0010. Parties, credentials (Argon2id), sessions with refresh-token rotation and reuse detection (`identity.spent_refresh`), challenges for email and phone codes (one row per party and purpose, attempts counted before the answer, expiry, a new code resets attempts only after the old one expired), and an outbox-driven email/SMS relay.

- Sign-up, resend and reset answer the same whether or not the address exists; every unproved code is the same 422.
- A repeat of a spent phone code fails; after a lost reply the customer asks for a new code (fixed 2026-12-24).
- **To add:** transaction PIN (Argon2id, attempt-limited) as step-up through eligibility (M2, before payouts open to customers); device binding for the mobile app (M5); legacy bcrypt hashes accepted and re-hashed at first sign-in (M6); `POST /v1/session/route` (M5).

### 9.2 Compliance (built)

ADRs 0006–0008. KYC cases with tiers 0 (email/phone), 1 (identity details verified) and 2 (document and address verified); a router sends Nigerian parties to Dojah (NIN) and others to Didit (hosted session); screening; compliance standing; idempotent submission (migration `0019`); Nigerian structured address with an order-preserving match against the verified address.

- Submission details are sealed (envelope encryption) before storage; no national id or document is logged or returned.
- Hand approvals are screened like automatic ones.
- **To add:** import of legacy verdicts at the same or a lower tier, with provider reference and reviewer, never raw documents (M6).

### 9.3 Staff, approval, controls, eligibility (built)

See §7.

### 9.4 Ledger (built)

See §6.

### 9.5 Payout (built; refinements in M2–M3)

ADRs 0004, 0005. The aggregate is a state machine; terminal states are immutable; every transition is conditional.

```
requested ─▶ reserving ─▶ reserved ─claim─▶ submitting ─▶ submitted ─▶ settled
     │            │           │                 │             │
     └▶ rejected  └▶ rejected └▶ released       └▶ uncertain  └▶ failed ─▶ reversed
        (no funds)               (pre-submission only)  (reconcile)    (funds returned, or parked in suspense)
```

- Reservation before any provider call; a claim before the call; `released` only if no submission ever started (database `CHECK`).
- `uncertain` is resolved by provider lookup with backoff, or by a four-eyes staff resolution with evidence.
- A reversal that the wallet cannot take is parked in `suspense`; staff can release it to the wallet by four-eyes.
- `payout_audit` re-derives the journals each payout should have and compares them with what was posted.
- The `httpprovider` kit (ADR 0005) adapts providers whose API fits a `Dialect`; a fake and a contract suite exist; the sandbox binary serves a fake provider.

**To build:**

| Item | Phase | Rule |
|---|---|---|
| `POST /v1/payouts` customer endpoint | M2 | Takes a quote id and beneficiary id only; amount, rate, fee and currency come from the quote. Policy, then quote and beneficiary-binding check, then reserve, in one transaction (R10) |
| `failed_unconfirmed` state | M3 | A provider "failed" moves the payout to `failed_unconfirmed`. The reservation is released only after corroboration (statement absence plus a second read) moves it to `failed`. A late success in `failed_unconfirmed` goes to `submitted`/`settled`; a late success after `reversed` goes to the staff reconciliation queue, never to an automatic change (R12) |
| Remittance | M3 | Not a separate context: a payout whose quote crosses currencies and whose destination is a beneficiary's provider binding |
| Interac security answers | M3 | Write-only secrets, encrypted, deleted once the payout is terminal |
| Nuvion and Flutterwave translators | M3 | `payout/adapters/{nuvion,flutterwave}` over `providers/*` |

### 9.6 Funding (built for Clear Junction)

ADR 0009. Receiving accounts (GBP/EUR IBANs) per party, pay-ins followed from webhook hints and provider reads, credit exactly once per provider receipt (journal key), refunds and returns checked before any credit, a pilot-party list enforced where accounts are created, readiness that fails closed when the clearing account is missing, and a reconciliation job that compares Clear Junction's transaction report with our records and **never moves money**: differences are recorded in an append-only table and some kinds need a person to resolve.

- Unknown provider statuses do not credit. Only a captured, clean, self-consistent pay-in credits.
- **Open:** Clear Junction sandbox confirmation and one real reconciliation cycle (ADR 0009); moving the client to `providers/clearjunction` (M1).
- **To build (M3):** Nuvion funding sessions and Interac; Flinks bank verification if in scope (decision); `funding/adapters/{nuvion,flinks}`.
- **To build (M6):** carrying legacy IBANs and virtual accounts across, so customers keep them (confirm with Clear Junction that ownership does not depend on which system created the account).

### 9.7 Beneficiary (M2)

From R10, R11, W15 and the Laravel beneficiary review (v2 §D1).

- **Aggregate `Beneficiary`:** owner party, route (currency, country, rail), holder name, contact and address, rail details, `status ∈ {active, archived}`, `version`. One table, one writer.
- **Typed rail details**, no JSON bag: `NIPDetails{BankCode, AccountNumber}`, `EFTDetails{Institution, Transit, Account}`, `InteracEmailDetails{Email}`. The bank name is derived on the server from the bank code, never typed by the customer.
- **Edit creates a new version.** Any change to identity, address or bank details increments `version`. Bindings and verification evidence are bound to a version through `platform/binding`, so a stale binding can never be reused.
- **Delete is archive.** Archived beneficiaries cannot be quoted or paid. Archiving is refused while an open payout references the beneficiary. Provider counterparties are deactivated by a background job (housekeeping only).
- **Endpoints:** `GET/POST /v1/beneficiaries`, `GET/PATCH/DELETE /v1/beneficiaries/{id}`, `GET /v1/beneficiaries/fields?currency=&country=`. Nothing else writes beneficiaries.
- **Provider bindings:** `beneficiary.provider_bindings(beneficiary_id, version, provider, entity, environment, counterparty_ref, payment_detail_ref, state, reference)`, created at first quote, with the lease-and-recover pattern (§8.4).
- **Verification:** Flutterwave account resolve for Nigerian accounts; exact normalised name match; a 24-hour validity window; evidence bound to bank, account, name, currency, country, provider environment and beneficiary version.

### 9.8 Pricing (M2)

- **`Quote`** (immutable): source and destination money, rate as an exact ratio, fee legs (KweGo fee, provider fee, FX spread), expiry, provider quote reference, **beneficiary binding** (id, version, provider binding digest), agreement id. Stored server-side; the client sees an opaque id.
- **`FeeSchedule`** and **`ProviderAgreement`** are data with effective dates and a four-eyes approver. An agreement records provider, entity, environment, route, fee schedule, evidence reference (signed schedule or written confirmation) and effective period. It replaces Laravel's four contract registries (W19).
- A money command takes a quote id only. `RequestPayout` refuses a quote that has expired, belongs to another party, or whose beneficiary binding no longer matches the beneficiary's current version, **before reserving**.
- Rounding is half-even unless the fee schedule says otherwise, explicit at every multiplication.
- Parity: real Laravel quote and fee input/output pairs are replayed with `cmd/parity`; every difference is a recorded change or a defect (§16.4).

### 9.9 Transfer (M2)

Wallet to wallet on the platform, no provider: one journal (`customer_wallet` A → B), same currency only, policy action `transfer`, recipient resolved by an identifier that does not reveal whether an account exists, idempotent by key, step-up PIN.

### 9.10 Statement (M2)

A read model, never a source of truth. Customer history and statements over ledger entries joined to their business objects (pay-in, payout, transfer), cursor-paginated per `docs/api-conventions.md`. From M6 it also reads `legacy.transactions` for migrated customers, labelled as history from the previous platform.

### 9.11 Notification (M2)

Moves the outbox relay out of `identity/adapters/notify` into its own context and adds push. Consumes outbox events (`PayoutSettled`, `PayinCredited`, …) and sends email, SMS or push from catalogued templates. Never includes provider text, full account numbers or national ids. **Delivery is at least once:** recording a delivered message is retried within the lease (`identity/adapters/notify`). If it still fails, the message is sent again when the lease ends; the vendor takes no idempotency key, so that window is accepted and documented in the package.

### 9.12 Migration (M1 schemas, M6 import)

`migration.cohorts`, `migration.wallet_ownership(party_id, system ∈ {legacy, go}, since, cohort_id)` (authoritative), `migration.legacy_ids(legacy_table, legacy_id, new_id)` (the only place legacy identifiers appear), `migration.quarantine`. The `legacy` schema holds the read-only archive of imported history; nothing writes to it after import. See §17.

---

## 10. Providers

ADRs 0005, 0008, 0009, 0012. Documentation map: [`docs/srs/provider-api-documentation.md`](../srs/provider-api-documentation.md).

### 10.1 Package rules (ADR 0012)

- One package per provider under `internal/providers/<name>`: `client.go` (auth, signing, calls on `platform/httpx`: TLS only, no redirects, bounded reads, timeouts), `wire.go` (typed request and response structs; no `map[string]any`), `decode.go` (one function per endpoint), `webhook.go` (verification on raw bytes with timestamp tolerance), `testdata/` and `DOSSIER.md`.
- Writes are never retried by the transport; reads may be, a bounded number of times.
- Path segments are built only from validated identifiers and escaped with `url.PathEscape`.
- Each context that uses a provider writes a translator in `internal/<context>/adapters/<name>`. Business meaning lives there; wire meaning lives in the provider package.

### 10.2 Decoding rules

Each decode function returns a typed value, `ErrRejected{Code}` (definitely refused, for codes the dossier lists as definitive) or `ErrUnknown{Reason}` (anything else). **Unknown is the default.** Status first (2xx with an unreadable body, 3xx, 408, 429, 5xx and unlisted 4xx are unknown); envelope before data; any contradiction, more than one match for our reference, or a duplicate JSON key (`platform/jsonstrict`) is unknown; identifiers validated against the dossier's pattern; fields we use are strict, others tolerated; money never through a float; statuses through an explicit table; "not found" only after reading every page; nothing from the provider reaches a customer.

### 10.3 Fixtures and dossiers

- `testdata/<endpoint>/<case>.json` with `<case>.meta.json` (status, headers, expected outcome, source: `sandbox:<date>`, `production-redacted:<date>:<ticket>` or `docs:<url>`). Every decode function's table test runs every fixture; a fixture without an expectation fails.
- A production surprise becomes a failing fixture before it becomes a fix.
- Fixtures contain no personal data, credentials or real account numbers; redaction keeps lengths and character classes.
- `DOSSIER.md` sections: environments; endpoints with fixture links; status tables and definitive 4xx codes; idempotency; webhooks (events, signature, retries, ordering, source IPs); contradictions in the provider's documents; limits; reference prefixes (Go `KG-`, Laravel prefixes); open questions with dates. A pull request that changes `decode.go` updates the dossier.

### 10.4 Definition of "ported" (v2 §C6)

1. Typed wire structs and decoders for every endpoint used, with a fixture for every observed shape, including each shape fixed in Laravel's history.
2. Passes the shared port contract suite that every adapter and fake passes.
3. Claim keys or references verified in the sandbox to be honoured as idempotency keys, or the recover-by-reference pattern in place and tested.
4. Webhook verification tested against recorded signed payloads.
5. A dossier.
6. A reconciliation job and its alert.

### 10.5 Provider order (decision C-3, proposed)

| # | Provider | Contexts | Status |
|---|---|---|---|
| 1 | Clear Junction | funding (built), payout | built against the contract; sandbox confirmation open; move to `providers/` in M1 |
| 2 | Nuvion | funding (sessions, Interac), payout (NIP, CAD rails), pricing (FX quotes), beneficiary (counterparties), accounts | M3; fixture corpus from Laravel's history first |
| 3 | Flutterwave v3 | payout (NGN), beneficiary (account resolve) | M3; v4 once it covers what we use (owner, 2026-12-10) |
| 4 | Flinks | funding (CAD bank verification) | after the scope decision |
| 5 | Twilio, SMTP, Didit, Dojah | identity, compliance | built; Twilio, Didit, Dojah move to `providers/` in M1 |
| — | Cards, bills, crypto, other gateways | — | only after ADR 0002 decisions 1, 3, 4 |

---

## 11. PostgreSQL design

PostgreSQL 18, driver `pgx/v5`, hand-written SQL (v1 §10, v2 §B5).

- One schema per context, written **only** by that context's `adapters/postgres` (P3). Others read through the owner's `app` interface or a view the owner publishes.
- `uuid` primary keys (UUIDv7); `timestamptz` in UTC; money as `bigint` minor units with `char(3)` currency referencing `ref.currencies`; states as `text` with `CHECK`; `boolean`; `citext` or a normalised unique column for emails.
- `jsonb` only for archived provider payloads and opaque metadata; anything queried or constrained is a column.
- Foreign keys `ON DELETE RESTRICT`. Financial rows are never cascaded; deleting a customer is a state change plus a retention job.
- **Every invariant that fits goes in the database too:** `CHECK`, `UNIQUE`, `EXCLUDE`, foreign keys, deferred triggers, append-only triggers.
- **Migrations** are forward-only SQL in `db/migrations`, applied by `cmd/migrate`. From M1 the runner stores a SHA-256 per applied file and refuses to start if one changed. Destructive changes use expand-and-contract across two releases.
- **`sqlc`** is adopted when a context passes about 40 queries, or before `pricing` and `beneficiary` are written, whichever is first (v2 §B4). Decide at the start of M2.
- Least-privilege roles per binary (`api` and `worker` cannot alter schema; only the posting path writes ledger tables), statement and lock timeouts per role, point-in-time recovery with recorded restore drills (M4).
- `ledger.entries` is partitioned by month only once volume warrants it.

---

## 12. HTTP API

### 12.1 Conventions

[`docs/api-conventions.md`](../api-conventions.md) (ADR 0003): IETF standards; RFC 9457 problems through `internal/platform/problem` only; money as `money.Wire` strings; RFC 3339 UTC timestamps; UUIDv7 ids; `snake_case`; cursor pagination; `Idempotency-Key` on every state-changing request; `Retry-After` on 429; responses never cached; no internal or provider text, secrets or unnecessary personal data in any response.

### 12.2 Customer API

Contract: [`api/openapi.yaml`](../../api/openapi.yaml).

| Path | Status |
|---|---|
| `POST /auth/register`, `/auth/register/resend`, `/auth/verify-email`, `/auth/login`, `/auth/refresh`, `/auth/logout`, `/auth/password-reset`, `/auth/password-reset/confirm` | built |
| `GET /me`, `POST /me/phone`, `POST /me/phone/verify` | built |
| `GET/POST /kyc` | built |
| `GET/POST /funding/accounts` | built |
| `GET /v1/wallets`, `GET /v1/wallets/{id}/statement` | M2 |
| `/v1/beneficiaries…` (§9.7) | M2 |
| `POST /v1/quotes` | M2 |
| `POST /v1/payouts`, `GET /v1/payouts/{id}` | M2 (endpoint), M3 (real rails) |
| `POST /v1/transfers` | M2 |
| `POST /v1/session/route` | M5 |

**Versioning:** every customer route is under `/v1` (done 2026-12-24, with no unversioned aliases), as v1 §12.1 and ADR 0003 require. Webhooks, health and metrics are outside the customer API. The mobile client is generated from `api/openapi.yaml`.

### 12.3 Webhooks

`POST /webhooks/payouts/{provider}` and `POST /webhooks/funding/clearjunction` today; from M1 every provider webhook goes through the inbox (§8.6).

### 12.4 Staff API

A staff-only API on the same server (`api/staff.yaml`), for approvals, payout resolutions, controls, compliance review and reconciliation differences. Today staff actions run through `cmd/staffadmin` and the application services. The back-office front end is `templ` + `htmx` in this repository (decision 6, proposed); its UI work follows the CLAUDE.md UI rules. (M4)

---

## 13. Configuration, secrets and personal data

| Kind | Where | Rule |
|---|---|---|
| Boot configuration | Environment, parsed into one typed struct (`internal/bootstrap/config.go`) | The process refuses to start on a missing or invalid value; a vendor left unset stays a fail-closed placeholder |
| Secrets | Environment now; a secret manager later (decision 8) | Never in the database, never in logs; each has a key id so rotation is visible |
| Runtime controls | `controls` context | Typed, audited, four-eyes for money, default off |
| Provider agreements | `pricing.provider_agreements` (M2) | Reviewed data with evidence and effective dates |
| Personal data at rest | Envelope encryption (`platform/crypto`), key id per record | National ids, document numbers, KYC details, Interac answers. A dump alone reveals nothing |

---

## 14. Security

- Every trust boundary validates its input; no amount, currency, ownership, role or status is taken from the client (invariant 2).
- Authentication: Argon2id; short-lived access tokens; refresh rotation with reuse detection; constant-time comparisons; per-source and per-identity rate limits. Rate limits move to PostgreSQL in M1 so several API instances share them (today they are per process, ADR 0010).
- `httpx.ClientSource` trusts `X-Forwarded-For` only from configured proxies.
- Webhooks are verified on raw bytes with timestamp tolerance, before parsing.
- **Logging** is structured `log/slog`; logs carry ids, codes and outcomes, never bodies, secrets or personal data. Control characters are escaped. A redacting layer replaces the values of sensitive keys (passwords, tokens, account numbers, national ids, contact details and similar) with `[redacted]` in both log formats (`platform/logging/redact.go`). It is a backstop: call sites still log ids and codes, not personal data.
- `govulncheck`, `gosec` (in `golangci-lint`) and, from M1, `gitleaks` run in CI. The repository is public: nothing confidential, no provider payload with personal data, no credentials are committed (AGENTS.md).

---

## 15. Observability and operations

- Prometheus metrics on the worker (`:9100`); health (`/healthz`) and readiness (`/readyz`, fails closed when configuration or a required account is missing).
- Alerts and runbooks live in [`docs/operations.md`](../operations.md): stuck uncertain payouts, parked funds, audit discrepancies, stale jobs, sweep errors, funding differences.
- **To add:** OpenTelemetry traces across api → outbox → worker → provider, with W3C `traceparent` (M1); the unknown-outcome rate per provider endpoint (with the first vendor adapter, M3); a job and alert for `VerifyBalances` (M1); the nightly three-way control during migration (M4).

---

## 16. Testing and CI

### 16.1 The pyramid

Pure domain tests first; use-case tests with in-memory fakes; PostgreSQL integration tests through `platform/pgtest` (one throwaway database per test, from a template); provider contract tests against fixtures (and the sandbox, by hand); a handful of end-to-end journeys through the real HTTP stack with all middleware (`internal/bootstrap/e2e_test.go` is the pattern). A fake passes the same port contract suite as its real adapter.

### 16.2 Required tests for money changes

Expired or stale state; wrong owner; balance changed mid-flow; concurrent and duplicate authorisation; property tests for the ledger and pricing; the invariant each change touches (named in the pull request).

### 16.3 CI

`.github/workflows/ci.yml` today: `gofmt`, `go vet`, `go test -race` against a PostgreSQL 18 service, `govulncheck`, `golangci-lint`. **To add in M1:** `staticcheck` (run locally today), `gitleaks`, migrations applied from empty, OpenAPI lint (Spectral) and `kin-openapi` contract tests, the P1/P3/provider arch checks, and the large-file report. Target under ten minutes.

### 16.4 Parity with the Laravel behaviour (v2 §C7)

Port the invariants and intended behaviour, not the Laravel tests. For each capability: list the observable rules (validations, limits, fees, customer statuses, notifications); classify each as keep, change (with the reason) or drop, signed off by the owner; record real Laravel input/output pairs for pricing and fees and replay them with `cmd/parity`; shadow-compute read-only results for S3 cohorts before cut-over. **No shadow writes**: never send a provider request from both systems for one intent.

---

## 17. Migration from the Laravel application

ADR 0011 (proposed). Summary:

### 17.1 Stages

| Stage | On Go | Purpose |
|---|---|---|
| S1 | Staff and test parties | A full cycle with real providers at low value |
| S2 | New sign-ups only | No data import, no opening balances |
| S3 | Existing customers in cohorts | A cohort moves only if every capability its members used recently exists in Go |
| S4 | Everyone | Laravel read-only for history, then off |

Moving one capability at a time is rejected: every capability writes the customer's one wallet.

### 17.2 Fences in Laravel (the only Laravel changes)

1. **Sign-in fence:** Laravel refuses sign-in, refresh and reset for `users.platform_owner = go`, on every guard; cut-over revokes sessions and tokens.
2. **Wallet fence:** cut-over drains each legacy wallet to zero with one "moved to new platform" transaction and makes it inactive.
3. **Webhook forwarding compatibility.**

### 17.3 Cut-over for one customer

Skip anyone with money in flight → freeze in Laravel → re-check under lock → read from the replica after the freeze → reconcile (legacy balance against history and provider totals; mismatch quarantines) → create in Go in one transaction (party, roles, KYC verdict, beneficiaries, provider bindings, wallets, opening journals) → drain in Laravel (equal to the opening journal) → verify and log to `docs/migration/`. Four-eyes approval per cohort. Rollback before the customer transacts on Go is a reversing pair; after, it is an outbound migration that needs the owner.

### 17.4 Webhooks and shared provider accounts

Go is the webhook front door per provider once its adapter exists: verify, store, route by `KG-` prefix or by `wallet_ownership`; legacy-owned events are forwarded to Laravel byte for byte with the original signature headers; unknown owner is held and alerted. Separate provider accounts where the provider allows it; otherwise each system reconciles only its own prefixes, and a nightly three-way control compares Go ledger totals plus legacy balances with the provider balance per currency.

### 17.5 Data

History is archived into `legacy` as-is and never posted to the ledger; opening balances only. Rows that fail Go's constraints go to quarantine for a person (excess decimal places, case-insensitive duplicate emails, beneficiaries whose two representations disagree). Passwords keep their bcrypt hash and are re-hashed at first sign-in; PINs likewise if they are one-way hashes. KYC imports verdict, tier, provider reference and reviewer, at a lower tier if Go would not grant it; encrypted legacy fields are decrypted only inside `cmd/legacyimport` and re-encrypted in the same process. Customers keep their IBANs and virtual accounts; active Nuvion counterparties carry across. Only `cmd/legacyimport`, `cmd/parity` and `migration/adapters/legacy` may import a MySQL driver, with read-only replica credentials.

### 17.6 Mobile app

One app, two backends, chosen per customer through `POST /v1/session/route` (rate-limited, same answer shape for unknown identifiers). New sign-ups always go to Go. A minimum app version is set before S3.

---

## 18. Open decisions

All need the owner. The plan marks which phase each blocks.

| # | Decision | Recommendation | Blocks |
|---|---|---|---|
| ADR-1 | Scope: what to drop | Drop CMS, chat, marketplace, trades, gift cards, dormant gateways unless usage says otherwise | M2 scope, M6 |
| ADR-2 | Agents and merchants | Roles of one party, or not migrated if not live | M6 |
| ADR-3 | Crypto | Out of scope | — |
| ADR-4 | Virtual cards | One issuer, later | — |
| ADR-5 | Customer web portal | API and mobile first | — |
| ADR-6 | Back-office front end | `templ` + `htmx` in this repository | M4 |
| ADR-7 | Laravel Go | Not for the core | — |
| ADR-8 | Hosting and secret manager | Needs a cloud choice | M4 |
| ADR-9 | Jurisdictions and retention | Compliance to confirm (CA, NG, UK/EU) | M4 |
| ADR-10 | Team size and sequencing | Needed for estimates | plan durations |
| C-1 | Migration strategy | Customers whole, new customers first | M4 |
| C-2 | S2 capability set | §1 table | M2 scope |
| C-3 | Provider order | §10.5 | M3 |
| C-4 | Laravel changes allowed | Only the two fences, the drain transaction type and webhook forwarding | M4 |
| C-5 | Minimum mobile app version | Set before M7 | M7 |
| C-6 | Laravel freeze | From M5, security fixes, provider-mandated changes and C-4 only | M5 |
| new | Flinks in scope for CAD funding? | Decide with C-2 | M3 |
| new | Push notification provider | Choose with the mobile team | M2 |

---

## Appendix A. Laravel to Go mapping

| Laravel | Go |
|---|---|
| `users`, `agents`, `merchants` | `identity.parties` (+ roles), `migration.legacy_ids` |
| `user_wallets` and twins | `ledger.accounts` (`customer_wallet`) + opening journal |
| `transactions` (history) | `legacy.transactions` (archive), read by `statement` |
| `receipients` (columns + `gateway_fields`) | `beneficiary.beneficiaries` (typed, versioned) |
| `nuvion_counterparties` | `beneficiary.provider_bindings` |
| `nuvion_remittance_intents` + `transactions` + `payout_execution_claims` | `pricing.quotes` + `payout.payouts` |
| `nuvion_corridors` | `controls.corridors` |
| `nuvion_fee_versions`, `Nuvion*ContractRegistry` | `pricing.fee_schedules`, `pricing.provider_agreements` |
| `nuvion_entities`, `nuvion_accounts`, `nuvion_account_details` | funding bindings over `providers/nuvion` |
| `user_virtual_accounts`, `clear_junction_iban_allocation_intents` | `funding.accounts` |
| `webhook_events` | webhook inbox, designed with its first consumer (M1) |
| `idempotency_records` | idempotency key on the created record (`compliance.cases`, ledger journals) |
| `basic_settings`, `module_settings`, Nuvion settings rows | `controls` |
| `payment_gateways.credentials` | secret manager (never the database) |
| `*_kyc_data` | `compliance.cases` (verdict, tier, reference; sealed details) |

## Appendix B. Reference prefixes

| System | Prefix | Used for |
|---|---|---|
| Go | `KG-` | Every reference Go sends to a provider: claim keys, `unique_reference`, `meta.kwego_reference` |
| Laravel | `NUVRMT-`, `KWCP-`, others | Listed per provider in its dossier (M1, M3) |
