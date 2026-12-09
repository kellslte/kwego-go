-- The platform fee of a payout, separate from the amount the provider receives.
-- The wallet is debited amount + fee; settlement posts the fee to fee revenue.
ALTER TABLE payout.payouts ADD COLUMN fee bigint NOT NULL DEFAULT 0 CHECK (fee >= 0);

-- A fee is part of the customer's agreed price: it never changes after creation.
CREATE FUNCTION payout.guard_fee() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.fee <> OLD.fee THEN
    RAISE EXCEPTION 'payout fee is immutable';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER payouts_guard_fee BEFORE UPDATE ON payout.payouts FOR EACH ROW EXECUTE FUNCTION payout.guard_fee();
