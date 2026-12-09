# ADR 0002: Open decisions (owner's call)

None of these block the scaffold. Each needs an answer before the capability it gates is built.

| # | Decision | Recommendation | Gates |
|---|---|---|---|
| 1 | Scope: what to drop (CMS, chat, marketplace, trades, gift cards, dormant gateways) | Drop unless production usage says otherwise | Everything after the ledger |
| 2 | Agents and merchants as roles of one Party | Keep as roles; confirm both are live | Identity |
| 3 | Crypto | Out of scope | Money type |
| 4 | Virtual cards | One issuer, defer the rest | Provider adapters |
| 5 | Customer web portal | API + mobile first | Delivery surface |
| 6 | Back-office front end | templ + htmx in this repo | Build chain |
| 7 | Laravel Go | Not for the core; reassess at 1.0 | Delivery adapter |
| 8 | Hosting and secret manager | Needs cloud choice | Deployment |
| 9 | Jurisdictions and retention (CA, NG, UK/EU) | Compliance to confirm | Data model |
| 10 | Team size and sequencing | Needed for any estimate | Plan |
