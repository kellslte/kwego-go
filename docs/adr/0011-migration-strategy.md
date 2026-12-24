# ADR 0011: Migration strategy: move customers whole, new customers first

Status: proposed. The owner decided on 2026-12-23 to migrate the Laravel app to Go. The strategy below is a recommendation; decisions C-1 to C-6 (end of this ADR) need the owner's answer before phase M4. Source: spec v2 Part C (confidential, kept outside this repository), carried into [`docs/spec/platform-spec.md`](../spec/platform-spec.md) §17; phases tracked in [`docs/plan/implementation-plan.md`](../plan/implementation-plan.md). This ADR replaces the spec v1 §15.1 rule of routing traffic to each system per capability.

## Context

- **A wallet can have only one owner.** If two systems write one balance, nothing proves the balance is right (audit W1).
- **Laravel cannot be fenced capability by capability.** Its policy is spread across controllers and middleware (audit W5), so a guard added to some money paths misses others. Only fences at points every path shares will hold: **sign-in** and **the wallet row**.
- **Both systems share provider accounts** (Clear Junction, Nuvion, Flutterwave) until Laravel is retired.
- **Customers keep what identifies them:** issued IBANs and virtual accounts, saved beneficiaries, and their history.
- **The mobile app is the main client.**

## Decision

### Migrate customers whole, in four stages

| Stage | On Go | Note |
|---|---|---|
| S1 | Staff and test parties | Real providers, low value, one full reconciliation cycle |
| S2 | **New sign-ups only** | No data import and no opening balances. Go must offer what a new customer needs on day one (C-2) |
| S3 | Existing customers, in cohorts | A cohort is eligible only if every capability its members used recently exists in Go, according to production usage data |
| S4 | Everyone | Laravel becomes read-only for history, then is switched off |

Moving one capability at a time is rejected, because every capability of a customer writes that customer's one wallet.

### Ownership

- `migration.wallet_ownership(party_id, system, since, cohort_id)` in Go is authoritative.
- Laravel's `users.platform_owner` (`legacy` by default) mirrors it and acts as the fence.
- `migration.legacy_ids` (legacy table and id, mapped to the new id) is the only place legacy identifiers appear.

### Laravel changes (the only ones allowed for migration)

1. **Sign-in fence.** Laravel refuses sign-in, token refresh and password reset for a user with `platform_owner = go`, on every guard. Cut-over revokes all of that user's sessions and Passport tokens.
2. **Wallet fence.** Cut-over drains each legacy wallet to zero with one recorded "moved to new platform" transaction and sets `user_wallets.status` inactive. Any path the first fence missed finds a zero, inactive wallet.
3. **Webhook forwarding.** Laravel's webhook endpoints keep accepting events forwarded from Go (see below).

### Cut-over for one customer

Run by `cmd/legacyimport` with four-eyes staff approval:

1. **Skip anyone with money in flight.** A customer with any legacy transaction, intent, payout, manual funding or card authorisation that is not terminal is not migrated in this window.
2. **Freeze** in Laravel: set the fence and revoke sessions.
3. **Re-check** step 1 under lock. If anything appeared since, unfreeze and skip.
4. **Read** from a replica, at a position after the freeze.
5. **Reconcile.** The legacy balance must match its history where that can be computed, and cohort totals must match provider-side totals. A mismatch quarantines the customer: they stay frozen in Laravel, and nothing is created in Go.
6. **Create in Go in one transaction:**
   - party and roles;
   - the imported KYC verdict;
   - beneficiaries and provider bindings;
   - wallets, each with one opening journal (`equity_opening` to `customer_wallet`) keyed `migration:<cohort>:<legacy_wallet_id>`.
7. **Drain** the legacy wallet. The drain amount must equal the opening journal.
8. **Verify and log.** The Go balance equals the pre-drain legacy balance, the legacy balance is 0, and the control totals agree. The result is written to `docs/migration/`.

**Rollback:**
- **Before the customer transacts on Go:** post a reversing journal in Go, post a reversing Laravel transaction, and reset the fence.
- **After they have transacted on Go:** rollback is an outbound migration and needs the owner's approval.

### Webhooks: Go is the front door

- Each provider's webhook URL moves to Go once that provider's adapter is built.
- Go verifies the event and stores it in the inbox, then decides the owner by reference prefix, or by `wallet_ownership` for a credit to a customer account:
  - **Go-owned:** processed by Go.
  - **Legacy-owned:** forwarded to Laravel byte for byte, with the original signature headers, and retried.
  - **Unknown owner:** held and alerted, never guessed.
- **Check each provider before switching.** If Laravel's verifier depends on something forwarding cannot preserve (for example a source-IP allow-list), that provider's webhook stays on Laravel until its last legacy customer has migrated.

### Shared provider accounts

- **Separate accounts where the provider allows it.** ADR 0009 already requires Go to have its own Clear Junction wallet.
- **Otherwise, prefixed references.** Every reference Go sends starts with `KG-` (claim keys, `unique_reference`, `meta.kwego_reference`). Laravel's existing prefixes (`NUVRMT-`, `KWCP-`, ...) are listed in each provider's dossier. Each system reconciles only its own references.
- **A nightly three-way control** compares Go ledger totals plus legacy balances with the provider balance for each currency. Any difference pages someone.
- **Settlement liquidity is shared**, and each system sees only its own obligations. Keep a manual buffer until S4.

### Mobile app

- **One app, two backends, chosen per customer.**
- `POST /v1/session/route` takes the identifier entered at sign-in and returns the backend to use. It is rate-limited and returns the same answer shape for unknown identifiers, so it does not reveal whether an account exists.
- New sign-ups always go to Go.
- A migrated customer on an old app version receives a dedicated "update the app" error from Laravel's sign-in fence. A minimum app version is set before S3 (C-5).

### Data

**History:**
- Archived as-is into a read-only `legacy` schema, which the statement read model uses.
- **Never posted to the ledger.** Opening balances only.

**Rows that fail Go's constraints** go to quarantine for a person, never to silent fixing:
- an amount with more decimal places than its currency allows;
- case-insensitive duplicate emails;
- a beneficiary whose column and `gateway_fields` values disagree.

**Secrets and credentials:**
- **Passwords** keep their bcrypt hash, marked legacy, and are re-hashed to Argon2id at the first Go sign-in.
- **Transaction PINs** follow the same rule if Laravel stores them as one-way hashes; otherwise the customer must reset the PIN.
- **KYC:** the verdict, tier, provider reference and reviewer are imported, but no raw documents or id numbers. An approval Go would not grant imports at a lower tier.
- **Encrypted legacy fields** are decrypted only inside `cmd/legacyimport` and re-encrypted with Go's keys in the same process. Nothing is written to disk in the clear.

**Provider bindings** carry across, so customers keep their IBANs and the provider sees no duplicates:
- Clear Junction IBANs and virtual accounts;
- Nuvion entities and accounts;
- active Nuvion counterparties. Rows in `unknown`, `creating`, `recovering` or `profile_*` states are not imported.

### Phases and exit criteria

| Phase | Exit |
|---|---|
| M0 Decisions | ADR 0002 decisions 1, 2 and 8, and C-1 to C-6, answered and recorded |
| M1 Hardening | Provider clients in `internal/providers`; migration checksums; rate limits in PostgreSQL; `migration` and `legacy` schemas; `make check` green |
| M2 Missing contexts | `pricing`, `beneficiary`, `transfer`, `statement`, `notification`, with domain and use-case tests |
| M3 Nuvion and Flutterwave | CAD to NGN remittance end to end in the sandbox; both adapters meet the "ported" definition (spec v2 §C6) |
| M4 S1 | One production reconciliation cycle with no unexplained difference; three-way control running |
| M5 S2 | N weeks with no Sev-1 incident and no unexplained difference; mobile routing live (the owner sets N) |
| M6 Rehearsals | Two consecutive full `legacyimport` runs from a production replica into staging with no unexplained difference |
| M7 S3 | Each cohort passes cut-over step 8 |
| M8 S4 | Archive verified against the final dump; all webhooks on Go; legacy credentials rotated and revoked |

No durations are given. They depend on team size and on the decisions below.

## Decisions needed (owner)

| # | Decision | Recommendation |
|---|---|---|
| C-1 | Strategy | As above: customers whole, new customers first |
| C-2 | Capabilities available to new customers (S2) | Sign-up and KYC; GBP/EUR receiving accounts; CAD funding; CAD to NGN through Nuvion; NGN payouts and name check through Flutterwave v3; wallet transfers; statements; notifications. Cards, bills, crypto and marketplace not included (see ADR 0002) |
| C-3 | Provider order | Clear Junction, Nuvion, Flutterwave v3, Flinks, then others after the ADR 0002 scope decisions. Perfect Money is not used (owner decision, 2026-12-10) |
| C-4 | Laravel changes for migration | Only the two fences, the drain transaction type and webhook forwarding |
| C-5 | Minimum mobile app version | Set before M7 |
| C-6 | Laravel freeze | From M5, Laravel takes only security fixes, changes a provider requires, and the C-4 changes. New features are built in Go only |

## Consequences

- Each Laravel fence is a small change at a point every path shares. They are the only Laravel work the migration needs.
- The riskiest step, moving existing balances, is delayed until Go has run real money for new customers.
- A customer who uses a capability Go lacks waits for that capability. Product feels this as a cohort that cannot move yet, not as a partial migration.
- Webhook forwarding and prefixed references add an "unknown owner" state that operations must watch until S4.
- `cmd/legacyimport` and `cmd/parity` are the only code allowed a MySQL driver, with read-only replica credentials. `migration/adapters/legacy` is the only `internal` package that may import it; the architecture test must enforce this.
