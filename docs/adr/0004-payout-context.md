# ADR 0004: The payout context

Status: proposed. Implements spec §4.3, §8.2 and §9.1. No real provider is wired; only a fake and a contract suite exist.

## Shape

`internal/payout/{domain,app,adapters}`. The domain is a pure state machine; the app layer holds the use cases and the ports; adapters are PostgreSQL, the ledger, and a fake provider. Quotes, beneficiaries and the eligibility policy are ports with test fakes, because those contexts do not exist yet.

## The one pattern

Two stores (payout table, ledger) are never in one transaction. Every step is either

1. a **conditional state write that grants one actor the exclusive right** to perform an external effect (`requested -> reserving` before posting the reservation, `reserved -> submitting` before calling the provider), then the effect; or
2. an **idempotent effect followed by a conditional state write** (settle, release, reverse: the state changes first, the journal follows, `ledger_done` records completion).

A crash between the two leaves something the sweeper finishes. Every ledger journal key derives from the payout id and the step, so nothing posts twice.

## Rules this encodes

- Reservation precedes any provider call; the provider is called outside any transaction, with a timeout, after a durable claim.
- The provider sees only the server-generated claim key `kwego-po-<payout id>`.
- Only a payout that never reached `submitting` can be released (domain, and CHECK constraints in the database).
- An unknown outcome (timeout, error, zero-value result) becomes `uncertain`. Reconciliation acts only on a definitive provider answer. "Unknown" and "never heard of it" change nothing, so funds are never refunded on a guess.
- A late or contradictory provider event cannot move a final state; it returns `ErrConflictingOutcome` for a human.
- A definitive refusal before any claim (ineligible, beneficiary no longer verified) releases the payout; a transient failure (policy outage, lookup error, provider down) leaves it reserved.
- Insufficient funds ends the payout `rejected` and returns the same error on every retry.
- One payout per quote, ever (UNIQUE `quote_id`). The client supplies only a quote id.

## Deviations from the spec

- Added `reserving` (exclusive reservation claim) after review found a race in which a payout could be rejected while a concurrent resume had already reserved its funds. Every write by the claim holder is fenced on the version its claim produced, so a holder that went quiet, was reclaimed, and wakes up stands down instead of rejecting over the reclaimer. A test fails if the fence is removed.
- A missing or frozen customer wallet is a definitive refusal (`rejected`, `wallet_unavailable`); a missing platform account (in-flight, provider clearing) is a setup problem and is retried, never turned into a rejection. Each ledger step looks up only the accounts it posts to, so a decommissioned provider's clearing account cannot block returning a customer's money.
- An eligibility policy that cannot decide returns `ErrPolicyUnavailable` (retryable, fails closed, no internal text) and never cancels a reserved payout; only a definitive `ErrNotEligible` does.
- A request resumed from `requested` after its quote expired is rejected (`quote_expired`) instead of reserving at an unoffered price. Reclaiming a `reserving` payout re-checks expiry only while no reservation journal exists: once one is posted the reservation is a fact, and expiry after reservation never authorises a refund. A quote that has disappeared with nothing reserved is a definitive `quote_expired`.
- Only the balance-floor CHECK means "insufficient funds" in the ledger; any other constraint violation stays an internal error, because this context makes an irreversible decision on that answer.
- A retried provider event or a second `Reverse` finishes any journal the payout still owes instead of reporting done.
- A definitive provider rejection moves `submitting -> failed -> reversed` (the spec's graph), with the reversal journal posted after the state change.
- `StaleSubmitting` and `StaleReserving` are clamped above the call timeouts they must outlast.

## Known ceilings (marked `ponytail:` in code or listed here)

- A payout whose wallet is frozen or closed _after_ funds were reserved cannot be reversed: the release journal is refused every time. It stays `failed`/`released` with `ledger_done=false`, is retried and logged on every sweep, and needs a human (compliance hold). No staff flow exists yet.
- Fees are not separate legs yet; the quote amount is the total debited.
- `uncertain` payouts that the provider never resolves need a staff resolution flow (four-eyes, spec §4.2); none exists, so they stay uncertain and visible.
- No metrics or alerting yet. `Sweep` returns counts (including `StuckUncertain`, payouts unresolved past `AlertUncertain`) and logs conflicts and stuck payouts at error level; nothing consumes them.
- The sweeper is a function (`Service.Sweep`); nothing schedules it until the worker has jobs.
- A stale `reserving` holder that posts its journal after a reclaimer rejected the payout is unwound: the rejecting side checks `Ledger.Reserved` and releases a journal that should not exist. A rejected payout is kept on the sweep (`ledger_done=false`) until `StaleReserving` has passed, which outlasts any holder's call timeout, so a holder that posts and then dies is still found and unwound. The reserve journal key is idempotent, so no second post can follow.
- An `uncertain` payout moves to `submitted` when a late reply or a lookup shows the provider has it, and `MarkUncertain` applies only to a `submitting` payout, so a stale "unknown" can never downgrade an accepted one. Evidence is write-once in the database: `provider_reference`, `failure_code`, and `ledger_done` cannot be rewritten or reopened.
- `Sweep` calls `Lookup` for every open payout each pass, with no per-payout backoff; add one before a provider with rate limits.
- A provider lookup failure is logged and counted in `SweepResult.Errors`; nothing alerts on it yet.

## Gates before any live money

None of these block the contract-tested code; all block connecting a real provider.

1. A staff flow (four-eyes) for permanently `uncertain` payouts and for reversals blocked by a frozen wallet, with a suspense account so a refund is never silently dropped.
2. A consumer for `SweepResult` (metrics and paging) and a scheduled worker job that runs `Sweep`.
3. Fees as separate ledger legs, with their own reconciliation.
4. A real provider adapter that passes `providertest` against the provider's sandbox, with claim keys verified to be honoured as idempotency keys by that provider.
5. Owner confirmation of the interpretation of "IEEE standards" (ADR 0003) and the scope decisions in ADR 0002.
6. Before a webhook handler exists: `ProviderEvent` must carry the verified provider identity and `ApplyProviderEvent` must refuse an event whose provider is not the payout's own.
7. Sweep fairness for open payouts: rows that stay legitimately `submitted` or `uncertain` keep their `updated_at`, so past `SweepMaxPerStep` of them they can crowd out newer ones. Add a per-payout `last_checked_at` (also gives lookup backoff) before volume makes this real.
8. `record` treats a synchronous provider answer that contradicts a state a webhook already wrote as "newer state wins" without raising `ErrConflictingOutcome`; surface it the way `ApplyProviderEvent` does.
