# ADR 0006: Identity, compliance and onboarding come before more money handling

Status: accepted by the owner's direction (2026-12-09). Steps 1 to 5 are built; see ADR 0007 for steps 2 to 5. Implements spec Phase 3 ("Identity and policy").

## Decision

No further provider or money-movement work until the platform knows who is acting and whether they may. Order:

1. **Identity** (this ADR's first slice): `Party` with roles, credentials (Argon2id), email and phone verification, sessions with refresh rotation and reuse detection, lockout, no user enumeration.
2. **Compliance**: KYC tiers, verification submissions and verdicts behind a `KYCProvider` port, evidence minimisation, PII encrypted at rest.
3. **Controls**: typed, audited runtime switches and limits; four-eyes for money-affecting changes.
4. **Eligibility policy** (spec §7): one ordered chain (account active, email, phone, KYC tier, transaction access, control, provider ready, limits), a table of `Action -> checks`, and a test that every action has an entry. It replaces the payout context's `Eligibility` stub.
5. Staff principals and approval (four-eyes) for staff actions.
6. Only then: funding, further providers.

## Identity slice decisions

- **Tokens are opaque.** 32 random bytes, only their SHA-256 stored. No hand-rolled token format, no JWT. Revocation is immediate because lookup is server-side. Refresh tokens rotate on every use; presenting an already-rotated one revokes the whole family (theft signal).
- **Passwords:** Argon2id (`golang.org/x/crypto/argon2`, a vetted library), encoded with parameters so they can be raised later; length 12 to 128; never equal to the email. Breached-password screening is deferred (ponytail: add a k-anonymity check when a provider is chosen).
- **No user enumeration.** Registering an existing email and logging in with an unknown email behave like the normal paths: same response shape, a dummy hash is verified so timing does not leak, the real account owner is told by message.
- **Lockout:** five consecutive failures lock the credential for 15 minutes; a success resets the counter.
- **Verification codes:** six digits, stored hashed, ten minutes, five attempts, single use, a new code supersedes the old one.
- **Activation:** a party is `pending` until its email is verified. Phone verification is a separate flag that the eligibility policy reads per action.
- **Staff are not parties** (spec §12.2). They get their own principal type in a later slice.
- **The owner chooses the password, not the registrant.** Registration takes only an email and creates a customer account with an unusable placeholder credential. The password is set at email verification by whoever holds the code, so nobody can register someone else's address and keep a password on it. Agent and merchant roles are never self-assigned (a later, approved step grants them; the database refuses role changes through the party table).
- **Abuse limits (fixed after the first review).** A fixed-window rate limiter (`platform/ratelimit`) caps each action per source and per target (register, resend, verify, login, reset, phone start and verify; phone starts also per party per day). Resend is throttled to one per minute per party and purpose and carries the attempt count across codes, so resending never resets the guess budget. A password-reset flow clears a lockout, so locking someone out is not a lasting denial of service. Refresh tokens form a family: every spent token is remembered (`identity.spent_refresh`), so reusing any earlier one revokes the session; a session also ends at an absolute 90 days whatever its activity (database check as well as code). Hashing takes a context and a bounded semaphore (`ErrBusy`). Messages go through a sealed outbox and a relay with exponential backoff, so sending never slows a request or reveals whether an address has an account.
- **Limits that remain.** (1) CAPTCHA against SMS pumping needs a vendor. (2) The rate limiter is in process: with several API instances each has its own counters, so the effective limit is the limit times the instance count; move it to Postgres or a cache before scaling out (ponytail note in the package). (3) A stranger can still spend a victim's attempts on the current code within the per-source and per-target limits: a denial of service on activation, never a takeover. (4) No real email, SMS or KYC provider exists yet: placeholders fail closed (messages wait in the outbox, cases wait as `submitted`).
- **Not in this slice:** MFA (TOTP/WebAuthn), transaction PIN, device binding, HTTP handlers. Each is a port or use case added behind the same context; handlers wait for the OpenAPI contract.

## Consequences

The payout context keeps failing closed on its unwired `Eligibility` port until step 4 lands; nothing about money moves earlier.
