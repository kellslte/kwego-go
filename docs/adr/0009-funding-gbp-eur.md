# ADR 0009: GBP/EUR funding through Clear Junction (first money slice)

Status: built against a fake provider; not enabled. Implements spec Phase 4.

## Decision

- A customer on the pilot list opens one receiving account (virtual IBAN). It is multi-currency (Clear Junction confirmed this for the GB vIBAN, as recorded in the Laravel code): GBP or EUR arriving on it is credited to the wallet of that currency: provider clearing (funding) to customer wallet, one journal per provider order.
- **A webhook is a hint, never evidence.** After the signature check we store the order reference and nothing else. A worker asks Clear Junction what the order is and credits only from that answer. Replayed, reordered or edited notifications cannot move money, and the webhook and the retry path are one path.
- **Final** means `captured` with operational status `captured` and compliance `clean` or `approved`, one supported currency, exact amounts, net not above gross. Anything unrecognised is not final.
- **Two bindings must agree:** the receiving IBAN belongs to an account we opened, and the customer id on the order is that account's party.
- **Exactly once:** one row per provider order; the journal key is that row's id; the row is bound (`confirmed`) before the journal is posted and `credited` after, so a crash repeats safely. The database refuses to change a bound row.
- **A delayed credit is re-proved.** A confirmed payin whose journal is not yet posted is checked with the provider and eligibility again before posting.
- **Held, not lost.** A payin that cannot be credited yet stays `received` with a reason code and is asked about again with backoff (a refused one waits for the provider to announce it again).
- **Reversals** are never debited automatically: the row is flagged and the audit job fails until a person acts. Nothing can mark a flag resolved until staff approvals exist, so after a hand recovery the job stays failing; ledger mismatches are reported as separate errors.

## Who may

Opening an account: pilot list, active party with verified email (and phone when the SMS control is on), KYC tier 2, access not blocked, `funding.enabled`. Crediting: the same standing checks and a per-deposit limit (`fund_credit.limit.t2.gbp` / `eur`, default 0 = hold everything), but not the switch: closing funding must not strand money already sent.

## Account holder details

Name, date of birth, document type, number and the address come from the approved KYC case (the read is recorded). KYC holds the address in parts (line 1, line 2, city, state, postal code, country), so the provider gets them as verified: `street` is line 1 and line 2 joined, and the customer never retypes the address. The provider also wants birth place and the document's country and expiry, which KYC does not hold: the customer supplies those.

## Idempotency of `POST /funding/accounts`

Deliberately by party, not by `Idempotency-Key`: a party has one live account, so repeating the request, with any key or changed details, returns that account and never makes a second. If the order never reached the provider, only a repeat of this request resends it (the details are not stored), so a client posts again while the account stays pending. The header is required for consistency with the API conventions and is not stored.

## Refunds

An announced refund is recorded by its own reference, even if its payin has not arrived yet, and its status is asked from the provider. Until that says `declined`, an uncredited payin is held and a credited one is flagged. A partial refund holds the whole payin for a person.

## Reconciliation

`funding_reconcile` compares Clear Junction's transaction report (`POST /v7/gate/reports/transactionReport`) with our records. It never moves money: a pay-in we never heard of is recorded and then proved by the status check like any other.

- Each run reads the next period of at most seven days, going back 72 hours over what is already covered and stopping 15 minutes before now. A failed run covers nothing, so there are no gaps. The first run reads the last seven days.
- Runs are kept in `funding.reconciliations`; that table is the evidence for the phase 4 exit ("reconciles to the provider for a full cycle").
- A disagreement is kept in `funding.differences` and the job fails while any is open. `not_credited` closes itself once the order is credited with the reported amount, or once the report shows it returned while uncredited. A refund never closes it, even a full one: which refund amount is the one the payer got back is not confirmed, so a person decides. A refund or credit lookup that fails is kept as `refund_unchecked` or `credit_unchecked`, asked again by every run, and does not hold up later periods; a run spends at most three minutes on such lookups. These three get an hour's grace. The others (`amount_mismatch`, `reversed_after_credit`, `not_confirmed`, `provider_reversal`) need a person, and nothing can close them until staff approvals exist.
- A refund in the report is learned from its status, so a lost refund notification is caught.
- The report is scoped to `KWEGO_CLEARJUNCTION_WALLET_UUID` when set. **Go needs its own wallet**: on a wallet shared with Laravel, Laravel's deposits would be recorded here and held as `unknown_account`.

## Provider contract

Source of truth: Clear Junction's OpenAPI contract, `https://api-docs.clearjunction.com/openapi/openapi.yaml`, read 2026-12-10. Where the Laravel integration differs, the contract is followed:

| Subject                     | Contract                                                                | Laravel                                                 |
| --------------------------- | ----------------------------------------------------------------------- | ------------------------------------------------------- |
| `Authorization`             | `Bearer <sha512>` in requests and notifications                         | bare hash; rejects a notification that carries `Bearer` |
| Unknown reference           | HTTP 400, error code `016`                                              | (we first assumed 404)                                  |
| Document types              | `passport`, `driverLicense`, `idCard`, `other`                          | `passport`, `driver_licence` only                       |
| Required individual fields  | names, birth date, address, document with expiry at least a month ahead | also requires phone and birth place                     |
| `walletUuid`, `ibanCountry` | optional                                                                | always sent                                             |
| Refunds                     | separate `refundNotification` naming the original order                 | not handled                                             |
| Payin `returned` flag       | present                                                                 | not read                                                |

Inbound, a bare hash is still accepted, because production receives them today.

## Not done, and needed before a pilot

1. **Customer HTTP API.** Built (ADR 0010); `api/openapi.yaml` is the contract.
2. **A reconciliation cycle against the real provider.** Built against the contract only. To confirm in the sandbox: which time the report's period filters on (created or last changed); that `amount` is the net applied to the wallet, as the status endpoint's is; how a pay-in return or chargeback row names the original order; and whether the report is ever paged (the contract shows no paging).
3. **Sandbox confirmation** of what the contract leaves open: the values of `operStatus` and `complianceStatus` (we credit only `captured` with `clean` or `approved`); whether a payin can read `settled` after `captured` (today it is held, not credited); whether a refunded payin itself changes status; whether a GBP payin always carries the IBAN (it is optional for UK transfers, and without it the payin is held); which form of `Authorization` is sent.
4. **Account closed or blocked by the provider** (`virtualAccountActionNotification`) is not reflected: the customer keeps seeing the IBAN.

## Accepted limits

The provider accepts only unaccented Latin letters in names and a limited set in addresses; others cannot open an account. A verified address without a postal code, or with characters the provider does not take, cannot open an account (`address_unsupported`); nothing lets the customer verify a corrected address at the same tier yet (see ADR 0010). A case sealed before addresses had parts holds its old line as line 1 with no city, so it cannot open an account either. No KweGo fee on deposits (the provider's net amount is credited). One name string is split into first, middle and last. The payer's identity is not screened by us: we rely on the provider's compliance status.
