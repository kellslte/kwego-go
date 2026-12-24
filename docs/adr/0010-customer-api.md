# 0010. Customer API for sign-up, sign-in and KYC

Date: 2026-12-11. Status: accepted.

## Decision

The customer endpoints are thin HTTP adapters over the existing use cases: `internal/identity/adapters/api` (sign-up, email verification, sign-in, refresh, logout, password reset, phone) and `internal/compliance/adapters/api` (submit KYC, read its status). `api/openapi.yaml` is the contract.

- **Nothing reveals whether an account exists.** Sign-up, resends and reset requests answer 202 for every address; every unproved code is the same 422; an unknown address, a wrong password and a locked account are the same 401.
- **Rate limits key on the caller's address.** An IPv6 caller is limited by its /64, since it usually holds the whole block. `KWEGO_TRUSTED_PROXIES` names the proxies whose `X-Forwarded-For` is believed (an entry may carry a port or brackets); from anyone else the header is ignored, so a caller cannot pick its own bucket. Unset, the direct peer is the caller: behind a load balancer, set it, or every customer shares the balancer's bucket.
- **`Idempotency-Key` is required on every POST.** `POST /kyc` stores it on the case it opens: a retry with the key returns that case, however it moved on, and never pays the provider again (the key is matched to the party and tier; the details are sealed, so they are not compared). The others are safe to repeat as they are, with two exceptions the contract states: a refresh token presented twice ends the session, so `POST /auth/refresh` must not be blindly retried; and a retried `verify-email` or `password-reset/confirm` after a success answers 422, the code being spent.
- **KYC submissions are limited to five a day per party**, counted by the database as the case is inserted, so only a case that opens counts and the cap holds across instances, because each may call a paid provider.
- **A new phone number is held by its code until proved.** The verified number stays on the account until then, so a throttled or abandoned change cannot strip it.
- **Codes.** A code is queued for sending before it is stored, and stored even if the client has gone; a send that fails changes nothing. A spent code is never written back. A resend keeps the guess count of the code it replaces while that code is live, used up or not: it is the one guessing limit the database enforces across every API process. Two requests racing for a code: the first stored stands.
- JSON bodies are capped at 16 KiB and refuse unknown fields.

## Not done

- **Re-verifying an address at the same tier.** A Tier 2 customer whose verified address a provider cannot take (no postal code, letters outside its set) has no way to submit a corrected one: `POST /kyc` only moves up a tier.
- **Anyone who knows an address can keep its owner out of verification or password reset for a while**: five wrong guesses leave every new code dead until the spent one expires (ten minutes), and the per-address verify limit (20 an hour) can be spent too. Accepted: the alternative lets guessing scale with the number of API processes, which risks takeover. A CAPTCHA on code requests, or limits kept in the database per address and caller, is the fix.
- **Changing a verified phone number needs no step-up.** Anyone holding a session can prove a number they control and replace the verified one. Before anything relies on the phone for security (an SMS step-up on payouts), require the password, or a code to the old number, for the change.
- Session list and revoking other sessions; changing the email address or password while signed in.
- Duplicate JSON keys are not detected (RFC 7493 forbids them; the standard decoder keeps the last).
- Rate-limit counters are per process, and a full counter table refuses new callers (see `internal/platform/ratelimit`). Moving them to a shared store with eviction is the fix before running several instances or facing a large IPv6 address spread.
- `POST /funding/accounts` changed its malformed-body code from `bad_request` to `malformed_request` and now refuses trailing data; it had no clients outside tests.

**Update 2026-12-24:** every customer path is now under `/v1` (for example `POST /v1/kyc`, `GET /v1/funding/accounts`), as ADR 0003 and the platform spec require; the paths above are relative to it. There are no unversioned aliases. Webhooks, `/healthz`, `/readyz` and `/metrics` are not part of the customer API and stay where they were.
