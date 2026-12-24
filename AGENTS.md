# AGENTS.md — KwegoFx Project Instructions

## Purpose

This file defines how coding agents must work inside the KwegoFx repository. KwegoFx is the ground-up Go and PostgreSQL rebuild of the KweGo financial technology platform. Authentication, payments, wallets, the ledger, transactions, KYC, customer data, infrastructure and deployment code are security-sensitive.

These instructions apply to the whole repository unless a more specific `AGENTS.md` exists in a subdirectory. `CLAUDE.md` supplements this file with build standards; read both.

Status: pre-production (payout context built, no live provider). It is not in production and is not connected to the legacy PHP application (`KwegoFx/kwego`) or any of its data.

## Core Principle

Use the least privilege necessary.

Work only inside this checked-out repository and the approved local development environment. Do not access remote infrastructure, production services, staging services, the legacy PHP application's databases, or live customer systems unless the user gives a clear, task-specific instruction in the current conversation.

Never assume access is authorised merely because credentials, SSH keys, remote URLs or configuration files exist on the machine.

## Allowed Access

The agent may:

- Read and modify files inside this repository.
- Create source files, tests, migrations, documentation and local scripts.
- Run local build, lint, vet, vulnerability, test and formatting commands.
- Use the local throwaway PostgreSQL container `kwegogo-pg` (`make db-up`), and the per-test databases that `internal/platform/pgtest` creates and drops inside it.
- Use fakes and recorded fixtures for providers.
- Inspect environment-variable names in `.env.example` and the code that reads them.
- Check whether configuration values exist without displaying their values.
- Read (never modify) the legacy PHP repository to learn existing behaviour.
- Prepare patches, commits and pull-request descriptions.

## Access Not Authorised by Default

Do not do any of the following without explicit, current approval:

- Connect to production or staging servers or databases.
- Connect to the legacy application's databases (`sql_kwego_local`, `sql_kwego_staging`, `sql_kwego_net`) or import their data.
- Read or use production or staging credentials, or SSH keys.
- Access hosting panels, DNS, Cloudflare, GitHub administration, server consoles, domain management or cloud dashboards.
- Deploy to production or staging.
- Add a Git remote, push commits, create tags, merge branches or publish releases.
- Change DNS, SSL, firewall, cron, queue workers or server configuration.
- Trigger live payments, transfers, withdrawals, refunds, SMS, emails, KYC checks or webhooks.
- Install system-wide packages with `sudo`.
- Modify files outside the repository.
- Upload database dumps, logs, credentials or source archives externally.

When a task requires one of these, stop and state exactly what access is needed and why.

## Secrets and Environment Files

Never print, echo, copy into chat, log, commit, or include in patches:

- `.env` values
- API keys or secret keys
- webhook or signing secrets, encryption or KMS keys
- database passwords or DSNs that contain passwords
- private keys
- access or refresh tokens
- OTPs, sessions, cookies or signed URLs
- KYC or payment-provider credentials

Rules:

- Do not open or display a complete `.env` file.
- Do not add real credentials to `AGENTS.md`, `.env.example`, source, tests, fixtures, documentation or commits.
- Add only variable names and safe placeholders to `.env.example`.
- The user enters sandbox/test credentials manually into local `.env`.
- Never copy production or staging environment files or keys locally.
- Never hard-code credentials. Secrets come from the environment now and a secret manager later (spec §11); never from the database.
- Check configuration presence without revealing values:

```go
os.Getenv("KWEGO_DATABASE_URL") != "" // safe
```

Unsafe: printing `os.Environ()`, a whole config struct, or a DSN.

The only password in this repository is the local throwaway one for the `kwegogo-pg` container in the `Makefile`. It protects nothing and must never be reused anywhere.

## Local Environment Invariants

Before running code that writes to a database or calls a provider, verify the target is local.

Expected local settings:

```env
KWEGO_ENV=local
KWEGO_ADDR=127.0.0.1:8080
KWEGO_DATABASE_URL=postgres://kwego:CHANGE_ME@127.0.0.1:5432/kwego_local?sslmode=disable
KWEGO_TEST_DSN=postgres://postgres:<local throwaway>@127.0.0.1:55432/postgres?sslmode=disable
```

Rules:

- The database host must be `127.0.0.1` or `localhost`.
- `KWEGO_TEST_DSN` points only at the disposable `kwegogo-pg` container (port 55432). Tests create `kwego_test_*` databases there and drop them. Never point it at a shared server.
- Stop immediately when the host is remote, a provider is configured in live mode, or the target environment cannot be verified confidently.

## Local Database Safety

The local database may later hold sanitised data. Treat it as sensitive.

Allowed:

- Create and drop the per-test databases made by `pgtest`.
- Run reviewed pending migrations with `cmd/migrate` against the local database or a disposable test database.
- Use transactions for data fixes.
- Create targeted backups before risky local transformations.

Do not run without explicit approval:

- `DROP DATABASE` or `DROP SCHEMA` on anything `pgtest` did not create.
- `TRUNCATE` or bulk `DELETE` on major tables (the ledger refuses it by trigger; do not work around that).
- Bulk balance rewrites, or disabling triggers or constraints for convenience.
- `make db-down` against a container you did not start, or any Docker command that touches containers, volumes or images owned by another project or session.
- Importing a production or legacy database.
- Exporting sensitive data into the repository.

Migration requirements:

- Forward-only SQL in `db/migrations`, narrowly scoped, one concern per file, numbered in order.
- Never edit a migration that has been applied anywhere shared; add a new one.
- Destructive changes use expand-and-contract across two releases.
- Preserve existing data unless a reviewed transformation is required; validate expected rows before mutating; fail clearly instead of guessing.
- A migration must apply cleanly to an empty database (CI proves it) and be re-runnable by the runner (it records applied files).
- Ledger tables are append-only. Corrections are new journals, never edits.

## Provider Integration Rules

Provider access is restricted to sandbox or test environments, and only through a port (spec §9).

This includes Clear Junction, Flutterwave, Nuvion, Flinks, Didit, Dojah, Twilio, email, push, storage, webhooks, exchange-rate providers, and banking or transfer APIs.

Required behaviour:

- Use only sandbox/test credentials, stored only in local `.env`.
- Add missing variable names to `.env.example`, never real values.
- Confirm provider mode before making a request.
- Use test identities, phone numbers, emails and payment data.
- Never charge real cards or move real funds.
- Prevent local jobs from sending real SMS or email.
- Never point a test webhook at production; never point a production webhook at localhost.
- Prefer fakes that pass the shared port contract suite; use the sandbox only for contract tests.
- Disable or mock integrations with no safe sandbox.
- Do not invent environment-variable names; find them in the code that reads them and in `.env.example`.

Safe workflow for credentials: the agent identifies the variable names from the code, updates `.env.example` with empty placeholders, the user enters test credentials into local `.env`, the agent checks only presence, and no value ever appears in output, Git, logs, screenshots or documentation.

## Outbound Communication Safety

Local development must not contact real customers. Do not send real emails, SMS, OTPs, push notifications, WhatsApp messages, payment notifications, KYC requests or password-reset links. Do not start the `worker` against any real provider; only the `reference` provider (local sandbox) exists; a new provider follows the README "Add a provider" guide.

## Repository and Git Rules

Branch flow:

```
feature or hotfix branch
        ↓
develop
        ↓
staging
        ↓
main
```

The repository lives at `github.com/kellslte/kwego-go` and is **public**: anything committed is published when pushed, so nothing confidential (internal reports, provider payloads, customer data, credentials) is ever committed. Pushing, merging and opening pull requests still need the owner's explicit, current approval (see "Access Not Authorised by Default"). There is no `staging` branch yet; until there is, `develop` merges into `main` by pull request.

Before editing:

```bash
git status --short
git branch --show-current
```

Rules:

- Do not work directly on `main` or `staging` once the flow exists.
- Use focused branches with a prefix of `feature/`, `fix/`, `security/`, `ci/`, `release/`, `hotfix/` or `test/`, in lower-case kebab-case. Never include the word `codex`, in any case, in a branch name.
- Do not overwrite existing uncommitted user work.
- Do not merge or push without explicit approval.
- Do not create or push tags without explicit approval.
- Never force-push or rewrite shared history; never run `git reset --hard` or delete branches without explicit approval.
- Do not add attribution lines (`Co-Authored-By`, "Generated with …") to commits or pull requests unless the owner asks.

Never commit: `.env`, database dumps, credentials or private keys, certificates, logs with sensitive data, KYC documents, customer exports, local backups, provider payloads containing personal data.

Before proposing a commit:

```bash
git status --short
git diff --check
git diff --stat
```

Review the complete diff for secrets and unrelated changes.

## Scope Control

Make the smallest safe change that solves the stated problem.

Do not: refactor unrelated modules, rename public APIs unnecessarily, update dependencies without need (`go get -u ./...` is not a routine command), combine security, branding and feature work in one patch, edit applied migrations, or reach across a bounded-context boundary because it is convenient.

When an unrelated issue is discovered, document it and recommend a separate branch or issue.

## KweGo Terminology

Use approved customer-facing terminology in API text, messages and any UI:

| Avoid                     | Prefer                         |
| ------------------------- | ------------------------------ |
| Make Offer                | Request Better Rate            |
| Buyer / Seller            | Verified Member                |
| Request Money             | Payment Request                |
| Recipients                | Beneficiaries                  |
| Withdraw                  | Transfer Out or Withdraw Funds |
| Wallets                   | Accounts & Wallets             |
| P2P Trading               | FX Marketplace                 |
| P2P Live Chat             | Exchange Support Chat          |
| Peer-to-Peer Transfers    | Secure Money Transfers         |
| peer-to-peer transactions | secure digital transactions    |
| QRPay Pro                 | KweGo                          |

Internal code uses the ubiquitous language in spec §4.1 (`Party`, `Payout`, `Funding`, `Journal`, `Beneficiary`, …). That vocabulary is for code, database and engineers; the table above governs what customers read. Do not perform blind global replacements; check the API contract and history first. Do not modify external repository URLs merely because their names contain old terminology.

## Architecture Rules

These are enforced by `test/arch` and review; do not weaken either.

- Layout: `internal/<context>/{domain,app,adapters/...}` plus the shared kernel `internal/platform`.
- `domain` imports only the standard library, `internal/platform` and its own domain. `app` adds its own domain and other contexts' `app` packages only. `adapters` implement ports and may use third-party libraries. `platform` imports no context.
- `domain` and `app` never call `time.Now`, never import `net/http`, `math/rand`, `database/sql` or a database driver. Time and ids are injected.
- Ports are defined where they are consumed.
- Only the ledger context writes entries or balances, and only through `ledger/app`.
- No floats in money. Amounts are `money.Money`; on the wire they are `money.Wire`.
- No `util`, `common` or `helpers` packages.
- HTTP responses follow `docs/api-conventions.md` (RFC 9457 errors, RFC 3339 UTC timestamps, string money).

## Code Quality Expectations

Follow existing architecture and conventions before introducing new patterns.

For Go work:

- Use established project patterns; keep functions small and named for the domain.
- `context.Context` first on anything that does I/O; honour cancellation and deadlines, including provider calls.
- Wrap errors with `%w`; define sentinel and typed errors in the domain or app layer; map them to HTTP only in the adapter.
- No `panic` in request paths; no package-level mutable state; no `init()` side effects.
- Validate and authorise every protected operation; call the eligibility policy once at the start of every money-moving use case.
- Use one database transaction for related financial mutations, and conditional updates (`WHERE state = $expected`) for state changes.
- Never trust amounts, currencies, ownership, roles or payment status from client input.
- Preserve idempotency for requests, payment callbacks and webhooks.
- Never call a provider inside a database transaction.
- Do not log secrets, personal data or whole provider payloads. Use `log/slog` with redaction.
- Do not suppress errors without safe diagnostic logging.

For back-office or other frontend work: follow the existing component patterns, preserve accessibility and responsive behaviour, never expose server-side secrets to the client.

## Financial and Security Invariants

Treat these as high risk: balances and the ledger, exchange rates and quotes, transfers, payouts and withdrawals, refunds and fees, payment callbacks and webhook verification, KYC status, roles and permissions, password resets and OTP handling, encryption and decryption, audit logs.

The full list is `docs/invariants.md`. For such changes:

- Trace the full request path before editing.
- Identify every database write.
- Check authorisation and duplicate-request handling.
- Check transaction boundaries and lock order.
- Check rounding and currency precision.
- Check failure, retry and uncertain-outcome behaviour.
- Add focused tests, including a concurrency test where two requests can touch the same row.
- Never manually alter financial records without a reviewed migration or reconciliation procedure.
- Stop when invariants are unclear.

## Testing Requirements

Run the narrowest relevant tests first, then broader checks when reasonable.

```bash
gofmt -l .
go vet ./...
go test -race -count=1 ./internal/ledger/...   # focused
make test                                      # everything, incl. PostgreSQL (needs make db-up)
make unit                                      # no database; integration tests skip
golangci-lint run
staticcheck ./...
govulncheck ./...
```

`make unit` skipping the integration tests is not a pass for database code: run `make test` for anything touching SQL, migrations or concurrency.

At the end, report: tests run, tests passed, tests skipped and why, remaining risk or manual verification. Never claim a test passed without confirming output.

## Command Approval Rules

Routine, reversible local commands are allowed.

Ask before commands that are destructive, difficult to reverse, system-wide, network-enabled beyond fetching Go modules, credential-related, deployment-related, database-wide, likely to send external communication, likely to incur provider charges, or likely to affect Git history.

Before such a command, provide: the exact command, the target environment, the expected effect, the rollback or recovery plan, and why it is necessary.

## Required Stop Conditions

Stop and ask for clarification when:

- The target environment is ambiguous.
- A command may affect production, staging or the legacy application.
- A provider appears to be in live mode.
- Real customer data may leave the machine.
- A secret would need to be displayed.
- The database host cannot be verified as local.
- The current branch is `main` or `staging`.
- The worktree contains conflicting user changes.
- A migration affects more rows than expected.
- A ledger, payment or idempotency invariant is unclear.
- Tests reveal an unrelated serious defect.
- The requested action weakens authentication, encryption, validation, audit logging, authorisation, a database constraint or an architecture test.
- The task needs credentials or access not explicitly approved.
- The host is low on disk space and a command would fill it (check `df -h` before large builds, image pulls or cache work).

Do not guess around these conditions.

## Task Workflow

For every task:

1. Read this file, `CLAUDE.md` and any nested `AGENTS.md`.
2. Inspect Git status and current branch.
3. Restate the task and affected area.
4. Inspect relevant code before editing.
5. Identify security, database, provider and financial risks.
6. Propose a focused implementation.
7. Make the smallest safe patch.
8. Add or update tests.
9. Run relevant checks.
10. Review the final diff.
11. Report changed files, test results, risks and manual steps.
12. Do not push, merge, tag or deploy unless explicitly instructed.

## Final Response Format

```
Summary
- What changed.

Files changed
- Exact files and purpose.

Validation
- Commands run and results.

Security and data safety
- How secrets, providers and customer data were protected.

Remaining steps
- Manual configuration or verification still required.

Not performed
- Push, merge, deployment, live provider call, or other restricted action.
```

Keep all claims factual and supported by command output.

## Production Release Management

KweGo production releases use calendar versioning: `vYYYY.MM.DD.N`.

- A GitHub Release represents an exact revision actually deployed and validated in production.
- Create releases only after the exact deployed SHA, staging UAT, health validation, required migration and data checks, and production validation pass.
- The release tag points to the exact deployed `main` SHA and is never moved, rewritten, deleted or force-updated.
- Use `.N` increments for multiple releases on one date.
- Release notes distinguish code, migrations, production data and configuration, provider changes, UAT and validation, and limitations.
- Never create a production release from `develop` or `staging`; a failed or rolled-back deployment never becomes the latest release; advance the production marker last.

## Deployment Safety

- Do not use generic `git pull` or `git clean` or `git reset --hard` on deployment targets.
- Do not run broad production migrations automatically. Deploy exact SHAs (or image digests) and inspect the exact runtime diff first.
- Take a rollback backup before replacing runtime artefacts; keep the previous binary or image available.
- Provider writes and money movement require explicit authorisation.
- Prefer read-only validation during release verification.
- Agents may prepare deployment and rollback instructions. Opening, updating or merging a PR is not deployment authorisation.

## Local Validation and Hosted CI

- Fast local validation: `gofmt`, `go vet`, the focused tests for the change, `golangci-lint run`, `git diff --check` and a secret scan. Full local test runs are not a publication gate; hosted CI runs the full suite, `staticcheck`, `govulncheck` and the migration-from-empty check.
- A task, release policy or project operator may require broader testing for a high-risk change; follow it.
- Do not use `--no-verify`, disable safety checks, or report unexecuted checks as passed. Keep dependency findings (`govulncheck`) visible for reviewed remediation.
- Provider requests and money movement are never part of local validation. Only disposable test databases may be recreated.
- Report actual hosted results, including infrastructure errors. Pending, failed or unavailable checks are not successful validation and block merge.

## Workspace

Do source work in this repository's normal workspace so changes appear in the operator's Source Control view. Do not create temporary clones, alternate copies or hidden worktrees for permanent work; temporary paths are for diagnostics, disposable database infrastructure, logs and safety patches only. Before removing any temporary workspace, verify it holds no unique work.

## Production and Provider Safety

Repository work must not silently enable production liquidity policies, remove transaction freezes, initiate live provider requests or money movement, perform production payout canaries, or alter production credentials. Such actions require explicit operational authorisation and remain separate from ordinary code and PR work.
