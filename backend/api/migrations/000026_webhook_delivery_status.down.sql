DROP INDEX IF EXISTS idx_webhook_deliveries_status;
ALTER TABLE webhook_deliveries DROP COLUMN IF EXISTS status;
