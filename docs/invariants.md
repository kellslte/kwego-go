# Invariants charter

Every item below must be enforced by code, a database constraint, or a test. When you add a money-moving feature, say which invariants it touches in the PR.

Status: items marked **[enforced]** have a test or constraint in this repository today; the rest are charter for the capabilities not built yet.

These were learned in this codebase's reviews and incidents. **Every one becomes code, a constraint or a test.** Each cites the source in the repository's rules or this audit.

**Money**

1. **[enforced]** Money is an integer minor-unit amount with a currency; there are no floats in the domain.
2. Amounts, rates, fees, currencies, ownership and status are **never trusted from the client**; the server computes them from a quote.
3. **[enforced]** Debit, credit and the record of it are **one atomic ledger journal**.
4. **[enforced]** Journals balance to zero per currency; ledger rows are immutable.
5. **[enforced]** No overdraft except named internal accounts.

**Providers and outcomes**

6. **[enforced]** **Reservation before any provider call**; never debit again on top of a reservation.
7. **[enforced]** A claim (execution identity) is taken before the call and is server-generated and stable across retries.
8. **[enforced]** **No provider call inside a database transaction.**
9. **[enforced]** An uncertain outcome is recorded and reconciled; **never auto-refund a maybe-success**, never blind-retry.
10. **[enforced]** Only a _pre-submission_ failure may release a reservation, through the idempotent reversal.
11. **[enforced]** Verification or quote **expiry after submission** never authorises refund, retry or resubmission.
12. **[enforced]** Late, duplicate or out-of-order webhooks cannot resurrect or overwrite a terminal state.
13. **[enforced]** Unknown provider statuses fail closed.
14. Webhooks are verified (enforced for payout webhooks), archived and de-duplicated before they act.
15. **[enforced]** Idempotency keys are mandatory on mutating money operations and enforced by a constraint.

**Policy and safety**

16. **[enforced]** (payout) **One eligibility chain** decides every money-moving action, with a reason code logged; a test requires a rule for every action.
17. **[enforced]** (payout providers only) **Readiness fails closed**: an enabled row is not operational readiness; missing configuration means not ready.
18. **[enforced]** (payout, funding switches) Capabilities default to **off**; closing a switch is immediate and opening one needs a second person.
19. **[enforced]** Money-affecting control changes and payout resolutions need four-eyes approval (checked in the domain and by a database constraint) and leave append-only history.
20. **[enforced]** Blocking a party is immediate; restoring transaction access needs a second person.
21. Every execution path, not only the happy one, holds the guard: direct calls, alternative routes, retries, workers.

**Data**

22. **[enforced]** Financial rows are never deleted by cascade; accounts are closed, not erased.
23. **[enforced]** (KYC submissions, staff authenticator secrets, queued messages) Personal data is encrypted at rest and never logged; viewing it is permissioned and audited.
24. Verification evidence is bound to the exact bank, account, name, country and environment it was obtained for.
25. A name match is exact or refused; a near match is refused.
26. No secrets in the database, the repository or logs.

**Operations**

27. **[enforced]** (payout ledger audit job) Reconciliation is a scheduled, first-class process with alerts, not an incident response.
28. Every access to production-like systems is explicit and recorded.
29. Tests that need a database use their own, never a shared one.
