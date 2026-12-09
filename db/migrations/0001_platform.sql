-- Reference data and platform plumbing shared by every context.

CREATE SCHEMA ref;
CREATE TABLE ref.currencies (
  code     char(3)  PRIMARY KEY CHECK (code = upper(code)),
  exponent smallint NOT NULL CHECK (exponent BETWEEN 0 AND 4),
  enabled  boolean  NOT NULL DEFAULT false
);
-- Seeded disabled; enabling a currency is a deliberate, audited control change.
INSERT INTO ref.currencies (code, exponent) VALUES ('CAD',2),('EUR',2),('GBP',2),('NGN',2),('USD',2);

CREATE SCHEMA platform;

CREATE TABLE platform.idempotency_keys (
  principal_id    uuid  NOT NULL,
  key             text  NOT NULL,
  request_hash    bytea NOT NULL,
  response_status int,
  response_body   jsonb,
  created_at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (principal_id, key)
);

-- Transactional outbox: written in the same transaction as the state change.
CREATE TABLE platform.outbox (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  topic        text  NOT NULL,
  payload      jsonb NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  available_at timestamptz NOT NULL DEFAULT now(),
  attempts     int NOT NULL DEFAULT 0,
  processed_at timestamptz
);
CREATE INDEX outbox_pending ON platform.outbox (available_at) WHERE processed_at IS NULL;

-- Webhook inbox: verify, store raw (redacted), de-duplicate, then process.
CREATE TABLE platform.webhook_inbox (
  id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  provider          text  NOT NULL,
  external_event_id text  NOT NULL,
  received_at       timestamptz NOT NULL DEFAULT now(),
  payload           jsonb NOT NULL,
  processed_at      timestamptz,
  UNIQUE (provider, external_event_id)
);
