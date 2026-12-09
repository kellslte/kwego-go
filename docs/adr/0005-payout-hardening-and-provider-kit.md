# ADR 0005: Payout hardening and the provider integration kit

Status: accepted for the scaffold. Follows ADR 0004.

## Decisions

1. **Fees are separate legs.** The provider receives `Amount`; the wallet is debited `Amount + Fee`. An unset fee means none. `ledger.plan()` is the single source of the legs for reserve, release, settle and suspense; reconciliation (`VerifyLedger`) recomputes the expected legs from the payout and compares them with the journals actually posted.
2. **Suspense return route.** If the customer's wallet cannot take returned funds (frozen, closed), the money goes to a `payout_returns` suspense account and the payout records `ReturnRoute`. Funds are never dropped and never forced into a frozen wallet.
3. **Staff resolutions use four-eyes.** `payout_ops` requests, `payout_approver` decides, requester differs from approver (domain rule and DB `CHECK`). Actions: settled, failed, release_suspense. The audit table is append-only. The flow is service plus persistence only; HTTP exposure waits for the auth context.
4. **Uncertain never auto-refunds.** Unchanged from ADR 0004. Only staff resolution or provider evidence ends it.
5. **Lookup backoff.** `checked_at` with `LookupBackoff` (default 5 minutes) keeps open payouts from being polled every sweep and from crowding out newer rows.
6. **Provider identity.** Webhook endpoints are per provider. The verified endpoint stamps `ProviderEvent.Provider`; a payout belonging to another provider is refused.
7. **Provider kit.** `httpprovider.Client` owns transport safety (https only, no redirects, size cap, idempotency key = claim key, uncertain statuses become Unknown, no PII in errors). A provider supplies only a `Dialect` (and an `EventDialect` for webhooks). `Reference` is the worked example; `sandbox` is a local server with misbehaviours.
8. **Composition root.** `internal/bootstrap` reads `KWEGO_*` environment, builds adapters and jobs. Ports whose contexts do not exist are wired to stubs that fail closed with a non-definitive error, so an unwired port can never cause a payout to be rejected or refunded.
9. **Scheduler and metrics.** `internal/platform/jobs` (no overlap, timeout, panic recovery) and a small Prometheus-text registry. Metric names and alerts are listed in `docs/operations.md`.

## Consequences

- New providers cost a dialect, a catalog entry and a contract run, not a new service.
- The sandbox protocol is invented. It proves the kit, not any vendor's behaviour; each vendor's claim-key idempotency must be verified in that vendor's sandbox before live money.
- Multiple workers are safe because every job is idempotent and the claim states are fenced.
