# ADR 0003: Response shapes follow IETF standards

Status: accepted. The owner confirmed on 2026-12-10 that the standards meant are IETF's (an earlier note said "IEEE").

Response shapes follow the IETF RFCs listed in `docs/api-conventions.md`, with ISO and W3C specifications where those are the published reference. Money is a decimal string, never a number.

Implemented now: `internal/platform/problem` (RFC 9457) and `money.Wire`. Everything else is convention until the first handlers exist, then enforced by the OpenAPI contract tests.
