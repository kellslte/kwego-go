-- platform.idempotency_keys and platform.webhook_inbox came from the spec v1 sketch and were never
-- written or read. Each context that needed the guarantee built it where it fits:
--   - idempotency: the key lives on the row it created (compliance.cases, migration 0019; ledger
--     journals; payout claim keys), so a retry returns that record as it is now, not a stored
--     response snapshot;
--   - webhooks: handlers verify the raw bytes before acting; a late or duplicate payout event cannot
--     move a terminal payout; the funding handler stores only the provider's reference and re-reads
--     the provider. Clear Junction sends no event id for the inbox's unique key anyway.
-- An empty table nothing uses is a promise the schema does not keep. The cross-system webhook
-- inbox for the migration (ADR 0011) is designed with its first consumer, with its own table.
DROP TABLE platform.idempotency_keys;
DROP TABLE platform.webhook_inbox;
