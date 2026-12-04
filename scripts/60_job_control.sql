-- Reliable cancel/restart state transitions.
--
-- generation is the execution-attempt counter. It starts at 1 for newly
-- created jobs and is incremented by the restart transaction. Worker
-- status/progress writes are fenced by (guid, generation) together with
-- the current status, so an old execution can never write state or progress
-- back after a restart has started a new attempt.
--
-- Idempotent: safe to apply to databases created by the older schema
-- (where 10_schema.sql did not include the column) and to fresh ones.

ALTER TABLE jobs
    ADD COLUMN IF NOT EXISTS generation bigint NOT NULL DEFAULT 1;

-- Partial/support index for the fenced liveness and progress lookups.
CREATE INDEX IF NOT EXISTS jobs_guid_generation_index
    ON jobs (guid, generation);
