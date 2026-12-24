# Documentation

All documentation and planning for the Go platform lives here. The Laravel application (`kwego-web`) is used only as a reference for rules and provider behaviour; nothing in it is the source of truth for this repository.

| Path | What it is | When to read it |
|---|---|---|
| [`spec/platform-spec.md`](spec/platform-spec.md) | The specification: architecture, contexts, money, ledger, policy, providers, API, migration | Before designing or changing a feature |
| [`plan/implementation-plan.md`](plan/implementation-plan.md) | What is built, what comes next, phases M0–M8 with exit criteria | Before picking up work; tick tasks as they finish |
| [`invariants.md`](invariants.md) | The charter every money feature keeps | Before any money change; name the invariants in the PR |
| [`adr/`](adr/) | Architecture decision records, numbered | When a decision is made or changed |
| [`api-conventions.md`](api-conventions.md) | HTTP response standards | Before adding or changing an endpoint |
| [`operations.md`](operations.md) | Alerts, logs, runbooks, provisioning | When running or alerting on the system |
| [`srs/provider-api-documentation.md`](srs/provider-api-documentation.md) | Where each provider's API documentation is | Before writing a provider adapter |

**Precedence:** ADRs and `invariants.md` over the spec; the spec over the original 9 and 23 December documents, which are confidential and kept outside this public repository. A provider's `DOSSIER.md` (from phase M1, in `internal/providers/<name>/`) is the only place its behaviour is described.

**Older citations:** a bare "spec §n" in code comments, AGENTS.md, CLAUDE.md and ADRs 0001–0010 uses spec v1 numbering; `spec/platform-spec.md` maps those sections to its own. New text cites "platform spec §n".

**Planned:** `migration/` for cohort runbooks and cut-over logs (phase M6).
