# Operations

Worker exposes `/metrics` and `/healthz` on `KWEGO_METRICS_ADDR` (loopback only; `/metrics` is unauthenticated, so exposing it needs `KWEGO_METRICS_PUBLIC=true` behind a trusted network or proxy); the API exposes `/healthz` and `/readyz` (database ping).

## Alerts

| Condition | Meaning | Action |
|---|---|---|
| `payout_stuck_uncertain > 0` | Provider outcome unknown past the grace window | Check the provider by claim key; request a staff resolution |
| `payout_parked > 0` | Returned funds sit in suspense | Request `release_suspense` once the wallet is usable |
| `payout_audit_discrepancies > 0` | Posted journals disagree with payout state | Page. Do not fix by hand; investigate, then resolve through staff flow |
| `time() - job_last_success_timestamp_seconds{job} > 3 * interval` | A job stopped | Check worker logs |
| `rate(payout_sweep_errors_total[15m]) > 0` | Sweep steps failing | Check logs, provider reachability |
| `rate(payout_audit_errors_total[1h]) > 0` | Audit cannot run | Check database |

Other series: `payout_sweep_progress_total{step}`, `payout_audit_checked`, `job_runs_total`, `job_failures_total`, `job_last_run_duration_seconds`.

## Webhooks

`POST /webhooks/payouts/{provider}`: 401 bad signature (never retried into effect), 204 applied or ignored, 202 unknown payout / provider mismatch / conflicting outcome (logged, not retried), 500 transient (provider retries). Rotate a secret by listing old and new in `KWEGO_PROVIDER_<NAME>_WEBHOOK_SECRETS`, then removing the old.

## Staff runbook

1. `payout_ops` requests a resolution (settled / failed / release_suspense) with evidence.
2. A different `payout_approver` decides. Same person is refused.
3. The next sweep applies approved resolutions. Never edit payout or ledger rows directly; the database refuses it.

## Provisioning before the first payout

Set `KWEGO_PAYOUT_CURRENCIES` (for example `GBP:2,NGN:2`; required when a provider is enabled) and run `make migrate` then `make provision` (`cmd/provision`). It opens, idempotently, the platform accounts payouts need per currency: in-flight, suspense (`payout_returns`), fee revenue, and one clearing account per enabled provider. Run it again whenever a currency or provider is added.

The worker refuses to start, and the API's `/readyz` returns 503, while any of those accounts is missing: an enabled provider is not ready until its accounts exist.

## Webhook reference rule

A dialect may set `ProviderEvent.StrictRef` when the provider's webhook id is the same id it returned at acceptance. A settlement naming a different id is then held as a conflict (202, logged) instead of settling. Leave it off unless the provider's documentation confirms the ids are the same everywhere.
