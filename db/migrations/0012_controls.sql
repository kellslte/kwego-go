-- Controls: typed runtime switches and limits. Definitions live in code; this holds the current
-- values and an append-only history of every change.
CREATE SCHEMA controls;

CREATE TABLE controls.values (
  key        text PRIMARY KEY CHECK (key ~ '^[a-z][a-z0-9_.]{1,62}$'),
  value      text NOT NULL CHECK (length(value) BETWEEN 1 AND 64),
  version    bigint NOT NULL DEFAULT 0,
  updated_at timestamptz NOT NULL
);

CREATE TABLE controls.history (
  seq         bigserial PRIMARY KEY,
  key         text NOT NULL,
  old_value   text NOT NULL,
  new_value   text NOT NULL,
  actor       uuid NOT NULL,           -- who asked (or, for an approved change, the requester)
  approved_by uuid,                    -- the second person, when a four-eyes change
  request_id  uuid,                    -- the approval request that carried it, if any
  reason      text NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 1000),
  at          timestamptz NOT NULL,
  CONSTRAINT approver_differs CHECK (approved_by IS NULL OR approved_by <> actor)
);
-- An approved request changes a control exactly once, however often it is retried.
CREATE UNIQUE INDEX history_once_per_request ON controls.history (request_id) WHERE request_id IS NOT NULL;
CREATE INDEX history_key ON controls.history (key, seq DESC);

CREATE FUNCTION controls.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'control history is append-only'; END $$;
CREATE TRIGGER history_append_only BEFORE UPDATE OR DELETE ON controls.history
  FOR EACH ROW EXECUTE FUNCTION controls.append_only();
CREATE TRIGGER history_no_truncate BEFORE TRUNCATE ON controls.history
  FOR EACH STATEMENT EXECUTE FUNCTION controls.append_only();

CREATE FUNCTION controls.no_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'control values are never deleted'; END $$;
CREATE TRIGGER values_no_delete BEFORE DELETE ON controls.values
  FOR EACH ROW EXECUTE FUNCTION controls.no_delete();
CREATE TRIGGER values_no_truncate BEFORE TRUNCATE ON controls.values
  FOR EACH STATEMENT EXECUTE FUNCTION controls.no_delete();

-- A change that carries an approval must match a real, approved request by a different person.
-- This holds even if some future code path calls the store directly with made-up ids.
CREATE FUNCTION controls.check_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (NEW.request_id IS NULL) <> (NEW.approved_by IS NULL) THEN
    RAISE EXCEPTION 'an approver and an approval request go together';
  END IF;
  IF NEW.request_id IS NOT NULL THEN
    PERFORM 1 FROM approval.requests r
     WHERE r.id = NEW.request_id AND r.kind = 'controls.set' AND r.subject = NEW.key
       AND r.status = 'approved' AND r.requested_by = NEW.actor AND r.decided_by = NEW.approved_by;
    IF NOT FOUND THEN RAISE EXCEPTION 'no approved request matches this control change'; END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER history_check BEFORE INSERT ON controls.history FOR EACH ROW EXECUTE FUNCTION controls.check_history();
