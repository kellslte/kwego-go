# KwegoGo

Ground-up rebuild of the Kwego platform in Go on PostgreSQL: hexagonal architecture, domain-driven design, one ledger. Internal and confidential. **Status: scaffold, not in production, not connected to the PHP application or its data.**

## What exists

- `internal/platform/{money,id,clock,problem,pgtest}`: the shared kernel.
- `internal/payout`: the payout state machine, use cases (request, submit, provider events, reconcile, sweep), PostgreSQL repository, ledger adapter, a fake provider, and shared contract suites for the Repository, Ledger and PayoutProvider ports.
- `internal/ledger`: domain (journal and account invariants), app (the only way to post money), PostgreSQL adapter.
- `db/migrations`: `ref`, `platform` (idempotency, outbox, webhook inbox) and `ledger` schemas.
- `test/arch`: fails the build if the dependency rule is broken.
- `cmd/{api,worker,migrate}`: deployable shells.

## Run it

```sh
make db-up      # throwaway PostgreSQL 18 on 127.0.0.1:55432 (Docker)
make test       # all tests with the race detector, incl. PostgreSQL integration
make unit       # no database needed; integration tests skip
make check      # vet, golangci-lint, staticcheck, govulncheck, then tests
make db-down
```

Integration tests create and drop their own database per test (`internal/platform/pgtest`). They need `KWEGO_TEST_DSN`, which the Makefile sets for the local container only. Never point it at a shared database.

## Tooling

`golangci-lint`, `staticcheck` and `govulncheck` must be on `PATH` (`brew install golangci-lint`; `go install honnef.co/go/tools/cmd/staticcheck@latest golang.org/x/vuln/cmd/govulncheck@latest`, binaries land in `~/go/bin`).

## Read next

`AGENTS.md` and `CLAUDE.md` (how to work here), `docs/api-conventions.md`, `docs/adr/` (decisions and open questions) and `docs/invariants.md` (the rules every money feature must keep).
