# ADR 0003: Response shapes follow published standards

Status: proposed. Requested by the owner on 2026-12-09 as "response shapes should adopt IEEE standards".

IEEE publishes no standard for JSON or HTTP response bodies. I read the intent as "use real, published standards rather than a home-made shape", and adopted the IETF RFCs, ISO and W3C specifications listed in `docs/api-conventions.md`. IEEE 754 is relevant only in the negative: money is a decimal string, never a number.

Implemented now: `internal/platform/problem` (RFC 9457) and `money.Wire`. Everything else is convention until the first handlers exist, then enforced by the OpenAPI contract tests.

**Owner to confirm** the interpretation. If a specific IEEE standard was meant, name it and this ADR will be amended.
