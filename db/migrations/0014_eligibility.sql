-- Eligibility: every decision of the policy chain, with a reason code. Append-only.
CREATE SCHEMA eligibility;

CREATE TABLE eligibility.decisions (
  seq        bigserial PRIMARY KEY,
  party_id   uuid NOT NULL,
  action     text NOT NULL CHECK (length(action) BETWEEN 1 AND 40),
  allowed    boolean NOT NULL,
  reason     text NOT NULL CHECK (reason ~ '^[a-z_]{2,40}$'),   -- a code, never free text
  currency   text,
  minor      bigint,
  at         timestamptz NOT NULL,
  CONSTRAINT allowed_has_ok_reason CHECK ((reason = 'ok') = allowed)
);
CREATE INDEX decisions_party ON eligibility.decisions (party_id, seq DESC);
CREATE INDEX decisions_refused ON eligibility.decisions (at) WHERE NOT allowed;
CREATE FUNCTION eligibility.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'eligibility decisions are append-only'; END $$;
CREATE TRIGGER decisions_append_only BEFORE UPDATE OR DELETE ON eligibility.decisions FOR EACH ROW EXECUTE FUNCTION eligibility.append_only();
CREATE TRIGGER decisions_no_truncate BEFORE TRUNCATE ON eligibility.decisions FOR EACH STATEMENT EXECUTE FUNCTION eligibility.append_only();
