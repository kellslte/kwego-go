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

Release and settle need two system accounts per currency that no migration creates yet: the suspense account (label `payout_returns`) and fee revenue. Without them a frozen-wallet return or a payout with a fee fails with "account not found" on every sweep (visible only as `payout_sweep_errors_total`). Create them through the ledger before enabling a provider. A startup check for them is future work.
