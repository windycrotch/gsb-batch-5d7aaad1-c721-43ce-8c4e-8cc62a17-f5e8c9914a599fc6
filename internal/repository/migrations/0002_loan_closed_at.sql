-- 0002: lost-book case closure plus optimistic concurrency control.
--
-- A loan whose book the borrower has lost is closed as a terminal state,
-- the same way returned_at marks a normal return. The lost copy never
-- goes back to books.available_copies, so the invariant
--   total_copies == available_copies
--                  + open loans (returned_at IS NULL AND closed_at IS NULL)
--                  + copies lost via closed loans
-- keeps holding: a closed loan keeps occupying its copy, just permanently.
--
-- Like returned_at, closed_at is a stored timestamp and the "lost" status
-- stays derived (see models.Loan.Status) rather than becoming a mutable
-- status column, so it can never drift out of sync with the timestamps.
--
-- version is a monotonically increasing counter bumped by every state
-- transition (renew / return / close). Conditional UPDATEs carry the
-- version the caller read in their WHERE clause, so two requests racing
-- from the same snapshot can't both succeed: the first commit advances
-- version, the second matches zero rows and is reported as a conflict.
-- Sequential, non-overlapping operations read the fresh version and keep
-- working as before.

ALTER TABLE loans ADD COLUMN closed_at DATETIME;
ALTER TABLE loans ADD COLUMN version INTEGER NOT NULL DEFAULT 0;
