-- A graceful shutdown has to leave every delivery in a recoverable terminal
-- state: rows that were still in flight when the deadline hit used to stay open
-- forever, looking perpetually "sending" with nothing to replay. The explicit
-- status column lets the delivery list distinguish the three real states and
-- lets the replay endpoint refuse anything that is not a failed terminal row.
ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'sending';

-- Rows written before this migration derive their state from the old columns.
UPDATE webhook_deliveries
   SET status = CASE WHEN succeeded THEN 'succeeded'
                     WHEN completed_at IS NOT NULL THEN 'failed'
                     ELSE 'sending' END
 WHERE status = 'sending';

-- The drain sweep and the recovery sweeper both select unfinished rows. A
-- partial index keeps that lookup small once most deliveries have completed.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_status
    ON webhook_deliveries(status)
 WHERE status = 'sending';
