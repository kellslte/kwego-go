# Operations

Worker exposes `/metrics` and `/healthz` on `KWEGO_METRICS_ADDR` (loopback only; `/metrics` is unauthenticated, so exposing it needs `KWEGO_METRICS_PUBLIC=true` behind a trusted network or proxy); the API exposes `/healthz` and `/readyz` (database ping).

## Alerts

| Condition | Meaning | Action |
|---|---|---|
| `payout_stuck_uncertain > 0` | Provider outcome unknown past the grace window | Check the provider by claim key; request a staff resolution |
| `payout_parked > 0` | Returned funds sit in suspense | Request `release_suspense` once the wallet is usable |
| `payout_audit_discrepancies > 0` | Posted journals disagree with payout state | Page. Do not fix by hand; investigate, then resolve through staff flow |
| `ledger_balance_discrepancies > 0` | A materialised balance differs from the sum of its entries (`ledger_verify`, every `KWEGO_AUDIT_EVERY`); the account ids are in the error log | Page. Freeze money movement on those accounts (`payout.enabled`, `funding.enabled` off if widespread); never edit a balance by hand; find the posting that diverged |
| `time() - job_last_success_timestamp_seconds{job} > 3 * interval` | A job stopped | Check worker logs |
| `rate(payout_sweep_errors_total[15m]) > 0` | Sweep steps failing | Check logs, provider reachability |
| `rate(payout_audit_errors_total[1h]) > 0` | Audit cannot run | Check database |

Other series: `payout_sweep_progress_total{step}`, `payout_audit_checked`, `job_runs_total`, `job_failures_total`, `job_last_run_duration_seconds`.

## Logs

Every command logs one line per event to stdout in NestJS's layout and to a daily file, Laravel-style:

```
[Kwego] 4120  - 12/10/2026, 2:05:09 PM   ERROR [worker] job failed job=sweep err="provider timeout" +42ms
logs/worker-2026-12-10.log:
[2026-12-10 14:05:09] worker.ERROR: job failed {"job":"sweep","err":"provider timeout"}
```

`KWEGO_LOG_LEVEL` (debug|info|warn|error), `KWEGO_LOG_FORMAT` (`nest`, or `json` when a shipper parses stdout: the default changed from JSON to `nest`, so set `json` wherever stdout is parsed), `KWEGO_LOG_DIR` (default `logs` in the working directory, `off` to disable: use it on a read-only filesystem), `KWEGO_LOG_DAYS` (files kept per command, default 14, 0 keeps all). Files are mode 0600, one per command per local day; a new file starts with the first line after midnight. When the default directory cannot be created (read-only or unwritable working directory) the process logs to the console only and says so once on stderr; a directory you set explicitly must work or the process refuses to start. In `json` format the file is still written unless `KWEGO_LOG_DIR=off`. If the next day's file cannot be opened, the process says so once on stderr and keeps writing to the previous day's file. Colour is on only when stdout is a terminal and `NO_COLOR` is unset. Values of sensitive keys (anything containing `password`, `secret`, `token`, `authorization`, `cookie`, `api_key`, and exact keys such as `pin`, `otp`, `account_number`, `iban`, `nin`, `bvn`, `email`, `phone`, `address`, `body`) are written as `[redacted]` in every format; this is a backstop, so log ids and codes, not personal data, in the first place. Give a log line its Nest `[Context]` with `log.With("context", "Name")`.

## Stopping

`api`, `worker` and `sandbox` stop gracefully on SIGTERM or Ctrl-C; a second signal kills at once.

- **api**: `/readyz` starts failing immediately, the server keeps serving for `KWEGO_SHUTDOWN_DRAIN` (set it to your load balancer's deregistration delay, e.g. 5s on Kubernetes), then refuses new connections and gives in-flight requests `KWEGO_SHUTDOWN_GRACE` (default 30s, the api's write timeout). The database pool closes only after that. Exits 1 if the grace ran out with requests still in flight (their connections are cut; waiting for the pool to close is bounded to 5s more).
- **worker**: no new job run starts, and runs in flight are told to stop at once, so a sweep claims no further payout. A step already made irreversible (a provider call after its claim, and recording its outcome) runs to completion on its own bounded context. The worker waits up to `KWEGO_SHUTDOWN_GRACE` for the runs to return, but never less than a claimed payout's longest detached step (claim write + provider call + record + re-read, plus 5s: 65s at the payout defaults). Runs still going after that are left behind; the worker logs it and exits 1, and the next start (or the stale-submitting sweep) picks their work up. The message relay finishes the send in progress (at most 30s) and starts no other; untried messages go out after their 2-minute lease. `/metrics` stays up until the jobs have stopped.

A request still running at the end of the api's grace is cut; keep `KWEGO_SHUTDOWN_GRACE` at or above the 30s write timeout. Set the orchestrator's kill timeout (`terminationGracePeriodSeconds`) above drain + grace + 5s for the api (bounded pool close) and the worker's effective grace + 10s (metrics shutdown and pool close): at least 75s with the defaults.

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

## Identity-side contexts

Set `KWEGO_ENCRYPTION_KEYS` (`id:base64` of 32 random bytes, comma separated) and `KWEGO_ENCRYPTION_KEY_CURRENT`. To rotate: add a new key, make it current, redeploy; old data still opens with the old key. Never remove a key while data sealed with it exists. Without keys the API and worker start with payouts failing closed.

Create the first staff member with `KWEGO_STAFF_PASSWORD=... go run ./cmd/staffadmin -email ... -name ... -roles controls_admin`. The authenticator URI is printed once.

Opening payouts: a `controls_admin` requests `payout.enabled=true` and a per-tier limit such as `payout.limit.t1.ngn`; a different `controls_approver` approves. Until both exist, eligibility refuses (`capability_off`, `limit_not_set`). Closing the switch needs no approval.

Worker jobs: `identity_message_relay` (queued codes; failures retry with backoff; without a configured sender, messages wait in `platform.outbox` and are dropped after the retry cap; see "Email, SMS and KYC vendors"), `approval_sweep` (expires stale requests, retries approved ones whose owner failed), `kyc_sweep` (retries cases waiting on a provider). An approval stuck in `approved` or a KYC case stuck in `submitted` means a provider or owner is failing: check the `apply_failed` event or provider connectivity.

A staff member locked out by repeated bad sign-ins: `go run ./cmd/staffadmin -unlock EMAIL -operator NAME`. Enrolment needs `-operator NAME` too; both are written to `staff.events`.

## Email, SMS and KYC vendors

Each group is all-or-nothing: a half-set group fails startup (naming the variable, never a value). Unset groups stay fail-closed placeholders and the API/worker log a warning.

| Group | Variables | Notes |
| --- | --- | --- |
| Email (SMTP) | `KWEGO_SMTP_HOST`, `KWEGO_SMTP_FROM_ADDRESS` (required); `_PORT`, `_USERNAME`, `_PASSWORD`, `_ENCRYPTION` (`starttls` default, `ssl`, `none`), `_FROM_NAME` | Plain `none` only to a loopback host; credentials are never sent without TLS. |
| SMS (Twilio) | `KWEGO_TWILIO_ACCOUNT_SID`, `_AUTH_TOKEN`, `_FROM` | Phone codes go by SMS; every other code and the "account exists" notice go by email. |
| Nigeria KYC (Dojah) | `KWEGO_DOJAH_APP_ID`, `_SECRET_KEY`, `_MODE` (`production` or `sandbox`, no default); optional `_TIER2_WIDGET_ID` | NIN lookup. A customer from `NG` must submit an 11-digit NIN; verified only if date of birth matches and first and last names each equal a registry name exactly. |
| Other countries KYC (Didit) | `KWEGO_DIDIT_API_KEY`, `_WORKFLOW_ID`, `_ENVIRONMENT` (`production` or `sandbox`, no default); optional `_CALLBACK_URL` (https), `_TIER2_WORKFLOW_ID` | Hosted session: the case stays `submitted` with the link until the sweep reads an approved, correctly bound decision. |
| Screening | `KWEGO_SCREENING=provider_embedded` (optional) | Relies on the Didit workflow's AML step (any hit goes to a person). Needs Didit. Nigeria is screened with Dojah AML (only "No Match" is clear); without Dojah configured, Nigerian cases go to a person. |

Runbook:

- A case stuck `submitted` with an `action_url` is waiting for the customer to finish the Didit session; one stuck without a link means the provider is failing or unconfigured. Didit decisions in the wrong environment, for another workflow, session or case reference are sent to manual review (`binding_mismatch`), never approved.
- A Didit session is opened once per case and stored (write-once in the database); a crash between Didit creating a session and the case saving it can leave one unused session at Didit. It is harmless.
- Tier 2 is approved automatically only through the Tier 2 flows: the Didit Tier 2 workflow (ID verification, liveness, AML, proof of address) or the Dojah EasyOnboard widget (ID capture, selfie, address verification). Without them Tier 2 stops in manual review (`tier_two_manual_check`); screening runs after identity and an unwired screener leaves verified cases waiting.
- Without a screening setting, screening stays unwired and every case waits: set `provider_embedded` only after confirming the Didit workflow includes AML screening.

Vendor console setup before going live: publish the two Didit workflows and the Dojah Tier 2 widget, run each once in sandbox, and confirm the Dojah Tier 2 widget includes the ID, selfie and **address verification** steps (`data.id`, `data.selfie`, `data.address`); uploads under `additional_document` are not treated as proof. Enable a face match between the selfie and the ID in the widget. In the Didit Tier 2 workflow include proof of address and leave the name/address mismatch action at Review or Decline.

## GBP/EUR funding (Clear Junction)

Off unless the `KWEGO_CLEARJUNCTION_*` base URL, key, password and postback URL and `KWEGO_FUNDING_IBAN_KEY` are set (with the encryption keys). Clear Junction accepts calls only from allow-listed IP addresses, and rejects a request whose clock is more than 5 minutes off. To open it for a pilot: run `cmd/provision`; point Clear Junction's payin, refund and allocation notifications at `POST /webhooks/funding/clearjunction`; list staff party ids in `KWEGO_FUNDING_PILOT_PARTIES`; set the `fund_credit.limit.t2.gbp` and `eur` controls; then open `funding.enabled` (both need a second person). Read ADR 0009 first: it lists what must be confirmed in the sandbox.

Jobs: `funding_sweep` follows up accounts and payins; `funding_audit` fails when a credited payin does not match the ledger or was reported reversed, and warns about payins held for over an hour. `funding_reconcile` (every `KWEGO_AUDIT_EVERY`) compares the provider's transaction report with our records and fails while a difference is open:

```sql
SELECT order_reference, kind, amount, currency, first_seen_at FROM funding.differences WHERE resolved_at IS NULL;
```

| Difference | Meaning and action |
| --- | --- |
| `not_credited` | The provider completed a deposit we have not credited. See the payin's held reason below; it closes when credited. If it is held as `refund_announced`, confirm in the provider statement that the payer got everything back; nothing closes it yet. |
| `amount_mismatch` | We credited a different amount from the one reported. Compare with the provider statement. |
| `reversed_after_credit`, `provider_reversal` | The money went back at the provider. Recover by hand through the four-eyes process. |
| `refund_unchecked`, `credit_unchecked` | The provider could not be asked about a refund or a credit. Retried every run; if it persists, check the worker log and raise with the provider. |
| `not_confirmed` | A credit the report does not show and the provider does not confirm. Raise with the provider before anything else. |

| Held reason (`funding.payins.reason`) | Meaning and action |
| --- | --- |
| `not_final` | The provider has not finished. Wait. |
| `provider_refused` | Refused or returned by the provider. No credit; check with the provider if the customer disputes it. |
| `unknown_order` | The provider does not know the announced order. Investigate if it persists. |
| `unknown_account`, `binding_mismatch` | Money on an account or customer that does not match ours. A person must trace it with the provider. |
| `bad_evidence` | The provider's answer is not self-consistent. Raise with the provider. |
| `not_eligible` | Blocked or inactive party, or above the deposit limit. Resolve the cause; the next check credits it. |
| `wallet_unavailable` | The wallet is frozen or closed. |
| `refund_announced` | A refund of this payin was announced and not declined. It is not credited while that stands. |
| `reversal_reported` | A credited payin is no longer final at the provider. Recover by hand through the four-eyes process. |
