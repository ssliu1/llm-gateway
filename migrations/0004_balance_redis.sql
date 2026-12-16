-- Balance reservations in Redis (issue #20).
--
-- accounts.epoch numbers the Redis copies of an org's balance. Loading a copy from MySQL increases it, and so does a
-- reservation made directly in MySQL. A reservation made in Redis is written to the ledger only if the epoch is still
-- the one of the copy it was taken from, so a copy that missed a change can never be used to write money movements.
--
-- balance_txns.applied says whether a ledger row is already included in accounts.balance_micros / frozen_micros.
-- Rows written on the hot path (Redis reservations, every settle and release) are inserted with applied = 0 and folded
-- into the account row in batches, so requests no longer update the same accounts row. Existing rows are applied.
ALTER TABLE accounts ADD COLUMN epoch BIGINT NOT NULL DEFAULT 0;

ALTER TABLE balance_txns
  ADD COLUMN applied TINYINT NOT NULL DEFAULT 1,
  ADD KEY idx_unapplied (applied, org_id);
