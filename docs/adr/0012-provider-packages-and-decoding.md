# ADR 0012: Provider packages and decoding rules

Status: proposed. Implements rules P2, P8 and P9 of spec v2 (Part B, §B2–B3; confidential, kept outside this repository; carried into [`docs/spec/platform-spec.md`](../spec/platform-spec.md) §3.3 and §10). The changes are planned for migration phase M1 (ADR 0011). This ADR complements ADR 0005: the payout `httpprovider` kit stays.

## Context

- **In Laravel, provider answers are judged at every place they are used.** `NuvionOutflowLookup` changed 40 times in two weeks of December (audit W14). Each fix covered a response shape found late: a contradictory transfer read, an error marker nested inside a success, two list envelopes, a dot-segment id reaching a URL, and others. The question "what did the provider tell us?" decides whether money is released or held, and it was answered as loose PHP arrays in many places.
- **One provider serves several contexts.** Nuvion is used for accounts, funding, payouts, FX quotes and counterparties. Laravel's `NuvionClient`, shared by all of them, changed 32 times in the same two weeks. In this repository, a client placed inside one context can only be used by another context through that context's adapters (forbidden by `test/arch`), or by copying it.
- **Provider knowledge drifts when it lives in loose documents.** Laravel has 41 Nuvion notes, and a provider-rules file that its own CLAUDE.md requires reading does not exist (audit W20).
- **This repository today:**
  - Adapters live inside contexts: `funding/adapters/clearjunction`, `compliance/adapters/{didit,dojah}`, `identity/adapters/sms` (Twilio).
  - They decode responses into structs, which is good, but the decoding is inline with transport.
  - Request bodies are built as `map[string]any`.
  - There are no recorded fixtures (`testdata/` exists nowhere).
  - Transport safety is already shared in `platform/httpx`: no redirects, https only, and a bounded read.

## Decision

### 1. One package per provider, under `internal/providers/`

```text
internal/providers/<name>/
  client.go     authentication, signing, calls; built on platform/httpx
  wire.go       typed request and response structs, one pair per endpoint used
  decode.go     one decode function per endpoint (rules in §3)
  webhook.go    signature and timestamp verification on raw bytes
  testdata/     recorded fixtures (§4)
  DOSSIER.md    what the provider actually does, with evidence (§6)
```

- **A `providers/<name>` package imports only the standard library and `internal/platform/*`.** It knows nothing of contexts, domain types or ports. It returns its own typed results and outcomes.
- **Each context that uses a provider writes a small translating adapter**, `internal/<context>/adapters/<name>`. It imports `providers/<name>` and maps the typed results onto its own port (for example payout's `SubmitResult`). Business meaning lives there. Wire meaning lives in the provider package.
- **Only `internal/<context>/adapters/**` may import `internal/providers/**`.** `domain`, `app` and `platform` may not.
- **Customer request handlers (`*/adapters/api`) may not import a money-moving provider package.** They record intent; a worker calls the provider (spec rule P1, audit W17).
- **The payout `httpprovider` kit (ADR 0005) stays.** It is the generic payout adapter for providers whose API fits a `Dialect`. A vendor's `Dialect` is written in its context adapter, using the vendor's `wire` and `decode`.

### 2. Requests are typed

- **Every request body is a struct in `wire.go`. No `map[string]any`.** A typo in a field name becomes a compile error or a fixture diff, not a silent provider default.
- **Path segments are built only from identifiers that passed `decode`'s validation** (§3.4), and are escaped with `url.PathEscape`.
- **Writes are never retried by the transport.** Reads may be retried a bounded number of times. Write retries belong to the caller's claim or recovery pattern (§5).

### 3. Decoding rules

Each endpoint has one function, `decode<Endpoint>(status int, header http.Header, body []byte) (Result, error)`. Its result is a typed value. Its error is one of a closed set:

| Outcome | Meaning |
|---|---|
| success | a typed value |
| `ErrRejected{Code}` | definitely refused, with a code the dossier lists as definitive |
| `ErrUnknown{Reason}` | anything else; for a write, the operation may have happened |

**Unknown is the default.** A shape the function does not positively recognise is unknown, never success and never rejected.

1. **HTTP status first.**
   - 2xx with an unreadable or unrecognised body is unknown.
   - 408, 429, 3xx and 5xx are unknown.
   - A 4xx is a rejection only for codes the dossier lists as definitive; any other 4xx is unknown.
   - These match `httpprovider.uncertainStatus`.
2. **Envelope before data.** Read the provider's envelope (status, error markers) before the payload. An error marker anywhere in the part we read makes the answer "not success", even inside a 2xx or a nested object.
3. **Contradiction is unknown.** All of these are unknown, never resolved by picking one value:
   - two representations of one fact that disagree (top-level and nested ids, status and status reason, two amounts);
   - more than one record matching our reference;
   - **duplicate JSON keys** in a body we act on money with. The standard decoder keeps the last value; a token-level check in `platform/jsonstrict` refuses duplicates. This is also the fix for the duplicate-key limit noted in ADR 0010.
4. **Identifiers are validated.** Every provider id is checked against the pattern and length in the dossier before it is stored or used in a URL. Empty, non-string, dot-segment or oversized ids are refused.
5. **Unknown fields are tolerated; known fields are strict.** Providers add fields, so `DisallowUnknownFields` is not the default. Every field we use must be present, of the right type, and in its documented range. A missing field we need is unknown, not a zero value: use pointer or `json.RawMessage` fields where zero is a valid value.
6. **Money never passes through a float.** Amounts are decoded from `json.Number` or strings into `money.Money` using the currency's exponent. More decimal places than the currency allows, a negative amount where none is possible, or an unknown currency is refused.
7. **Statuses map through an explicit table.** Each status-bearing endpoint has a `map[string]Outcome` in `decode.go`, copied into the dossier. A status not in the table is unknown. Status reason text is never matched on unless the dossier records that the provider guarantees it.
8. **"Not found" needs proof.** A search by our reference concludes "absent" only after reading every page, with `has_next` false. A page cap, a missing cursor or an unreadable page makes it unknown (inconclusive).
9. **Nothing from the provider reaches a customer.** Errors carry sanitised codes only: no provider message, body or id. Logs carry the endpoint, status, provider request id and outcome, never bodies.

### 4. Fixtures

- `testdata/<endpoint>/<case>.json` holds the body. A sibling `<case>.meta.json` holds the HTTP status, relevant headers, the expected outcome and a `source`. The source is one of:
  - `sandbox:<date>`
  - `production-redacted:<date>:<ticket>`
  - `docs:<url>`, marking an example taken from the provider's documentation rather than observed.
- **Every decode function has a table test that runs every fixture for its endpoint** and asserts the expected outcome. Adding a fixture without an expectation fails the test.
- **A production surprise becomes a fixture before it becomes a fix.** The fixture is committed first, failing; then the decoder is corrected.
- **Every variant gets a fixture.** Where the provider's own documents disagree (for Nuvion, `payment_detail_id` optional on one page and required on another, and status sets that differ between pages), each variant has a fixture and the dossier records which one was observed.
- **Fixtures contain no personal data, credentials or real account numbers.** Redaction keeps lengths and character classes, so the patterns in §3.4 still apply.
  - `ponytail:` recording and redaction are done by hand for now, by someone authorised for the sandbox. Add a recorder command once a second provider is recording regularly.
- **Laravel's history is the first corpus.** For Nuvion, each shape that `NuvionOutflowLookup`, `NuvionClient` and the Nuvion reconciliation services were fixed for since October becomes a fixture before any Go Nuvion code is written.

### 5. Patterns every provider package supports

- **Idempotent writes** send our server-generated, stable key (a claim key or reference, prefixed `KG-` per ADR 0011). The dossier records whether the provider honours it, as verified in the sandbox.
- **Non-idempotent creates** (Nuvion counterparties and payment details) provide a by-reference list or find, so the context adapter can recover:
  - send `meta.kwego_reference` on create;
  - hold a leased claim row before the call;
  - after an unknown outcome, list and match by reference;
  - inconclusive means unknown, never a second create.
- **Webhooks** are verified on the raw bytes before parsing, with timestamp tolerance, then decoded under the same rules. A webhook is a hint, not evidence (ADR 0009): any money decision re-reads the provider.

### 6. The dossier

`DOSSIER.md` uses fixed sections:

1. Environments and base URLs.
2. Endpoints used, with links to their fixtures.
3. Status tables (the same tables as in `decode.go`) and which 4xx codes are definitive.
4. Idempotency: which calls are idempotent and by which key; which are not, and the recovery used.
5. Webhooks: events, signature scheme, retries, ordering, source IPs.
6. Contradictions in the provider's documents, and what we do about each.
7. Limits and rate limits.
8. Reference prefixes in use, for KweGo Go and for legacy Laravel (ADR 0011).
9. Open questions to the provider, with dates.

**Provider behaviour is described only here.** ADRs and `docs/srs/` link to the dossier rather than restating it. A pull request that changes `decode.go` updates the dossier in the same pull request.

### 7. Enforcement

- **`test/arch`:**
  - `providers/*` imports no context;
  - only `*/adapters/*` imports `providers/*`;
  - `*/adapters/api` imports no money-moving provider;
  - no `map[string]any` composite literal or `json.Unmarshal` into a map inside `providers/*`;
  - no `float32` or `float64` in `providers/*`, `domain` or `app`.
- **Each provider package must have a `decode_test.go` that reads `testdata/`.** The architecture test fails if it is missing.
- **Review checklist:** status-table changes match the dossier; every new outcome has a fixture.

### 8. Moving existing code (M1)

- Clear Junction moves to `providers/clearjunction`, leaving `funding/adapters/clearjunction` as the translating adapter.
- Didit and Dojah move to `providers/{didit,dojah}`, with compliance adapters left behind.
- Twilio moves to `providers/twilio`.
- In each: `map[string]any` request bodies become `wire.go` structs, decode functions are split out of the transport, and fixtures are added for every decode path that exists today.
- Behaviour must not change; the existing adapter tests are the check.

## Consequences

- **A new provider costs:** a package (wire, decode, fixtures, dossier), one translating adapter per context it serves, and a contract run. Business logic never needs to know a wire format.
- **The question "what did the provider tell us?" has one answer per endpoint, tested against evidence.** New shapes are added as fixtures, not as scattered defensive checks.
- **Decoders are strict, so a provider format change shows up as unknown outcomes and held money**, not as wrong money. Operations must watch the unknown rate per endpoint (add it to `docs/operations.md` with the first vendor adapter).
- **The move is churn in code that already works.** It is cheapest now, while three providers are built, and it must happen before Nuvion: otherwise Nuvion's client would sit in one context while four other contexts need it.
- **`platform/jsonstrict` is a new kernel package** with one job: detecting duplicate keys.
