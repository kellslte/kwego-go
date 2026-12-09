-- When the provider was last asked about a payout. Sweep backoff only: it is
-- not part of the payout's state, so it changes without a version bump.
ALTER TABLE payout.payouts ADD COLUMN checked_at timestamptz;
