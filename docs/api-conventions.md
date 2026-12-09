# API response conventions

Every HTTP response follows published standards. Where a rule is already code, the file is named.

## A note on "IEEE"

IEEE does not define JSON or HTTP response shapes; those come from the IETF (RFCs), ISO and W3C, listed below. The one IEEE standard that matters here is **IEEE 754** (binary floating point), and it is why money is never a JSON number: most JSON clients parse numbers as IEEE 754 binary64, which cannot hold decimal amounts exactly (see RFC 7493 §2.2). IEEE 754 is therefore a standard we design around, not adopt. If a specific IEEE standard was intended, record it in ADR 0003.

## Standards adopted

| Concern                                     | Standard                                                                    | Rule                                                                                      |
| ------------------------------------------- | --------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------- |
| JSON                                        | RFC 8259, I-JSON (RFC 7493)                                                 | UTF-8, no duplicate keys, no numbers that need more than IEEE 754 binary64 precision      |
| Errors                                      | RFC 9457 Problem Details                                                    | `application/problem+json`; `internal/platform/problem` is the only writer                |
| HTTP semantics, status codes, `Retry-After` | RFC 9110                                                                    | Correct method and status for the outcome; `429` carries `Retry-After`                    |
| Timestamps                                  | RFC 3339 (ISO 8601 profile)                                                 | UTC with `Z`, e.g. `2026-12-09T06:24:25Z`; never local time, never epoch numbers          |
| Dates without time                          | ISO 8601 / RFC 3339 `full-date`                                             | `2026-12-09`                                                                              |
| Currency                                    | ISO 4217                                                                    | Upper-case three letters; amounts per `money.Wire`: `{"amount":"12.34","currency":"GBP"}` |
| Country                                     | ISO 3166-1 alpha-2                                                          | `GB`, `NG`, `CA`                                                                          |
| Language                                    | BCP 47 (RFC 5646)                                                           | `en-GB`                                                                                   |
| Phone numbers                               | ITU-T E.164                                                                 | `+2348012345678`                                                                          |
| Identifiers                                 | RFC 9562 UUID (v7)                                                          | Lower-case canonical text                                                                 |
| Trace propagation                           | W3C Trace Context                                                           | `traceparent` accepted and propagated; no home-made request-id scheme                     |
| Idempotency                                 | IETF `Idempotency-Key` header (httpapi working-group draft, not yet an RFC) | Required on every state-changing request (spec §8.3)                                      |
| JSON Pointers in validation errors          | RFC 6901                                                                    | `"pointer": "/amount"`                                                                    |
| Contract                                    | OpenAPI 3.1 (JSON Schema 2020-12)                                           | `api/openapi.yaml` is the source of truth                                                 |

## Shapes

- **Single resource:** the object itself, no envelope.
- **List:** `{"data": [...], "page": {"next_cursor": "opaque-or-null"}}`; cursor pagination only.
- **Error:** a Problem object only. Members: `type` (`urn:kwego:problem:<code>`), `title`, `status`, `detail`, `instance`, plus extensions `code` (stable, machine-readable; clients switch on this) and `errors[]` (`pointer`, `code`, `detail`). `title` and `detail` are for humans and may change.
- **Field names:** `snake_case`. **Enum values:** lower `snake_case` strings. Absent and `null` mean different things; do not send `null` for "not applicable".
- **Money:** always `{amount, currency}`; amount is a decimal string with exactly the currency's places; negative amounts carry a leading `-`. Requests with more decimals than the currency allows are rejected, never rounded.
- **Never** in any response: internal error text, SQL, stack traces, provider messages, secrets, or personal data beyond what that client needs.

## Status codes in use

`200` OK, `201` created (with `Location`), `202` accepted (async work), `204` no content, `400` malformed request or missing `Idempotency-Key`, `401` unauthenticated, `403` forbidden, `404` not found, `409` state conflict, `422` well-formed but invalid (validation, insufficient funds, key reused with a different body), `429` rate limited, `500` internal, `503` temporarily unavailable.
