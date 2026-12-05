CREATE TABLE notification_service.forwarding_tasks (
    "id"              UUID DEFAULT gen_random_uuid() PRIMARY KEY,
    "notification_id" UUID NOT NULL REFERENCES notification_service.notifications(id) ON DELETE CASCADE,
    "channel_id"      UUID NOT NULL,
    "channel_type"    VARCHAR(255) NOT NULL,
    "channel_name"    TEXT NOT NULL DEFAULT '',
    "recipient"       TEXT NOT NULL DEFAULT '',
    "status"          VARCHAR(32) NOT NULL DEFAULT 'pending',
    "attempts"        INT NOT NULL DEFAULT 0,
    "last_error"      TEXT,
    "next_attempt_at" TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
    "created_at"      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
    "updated_at"      TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
    -- one notification must not be forwarded twice to the same channel and recipient
    CONSTRAINT forwarding_tasks_notification_channel_recipient_unique UNIQUE (notification_id, channel_id, recipient)
);

COMMENT ON TABLE notification_service.forwarding_tasks IS 'Persistent forwarding tasks for notifications. Survives service restarts so that failed forwards can be retried.';

-- used by the background worker to pick up due tasks
CREATE INDEX idx_forwarding_tasks_status_next_attempt ON notification_service.forwarding_tasks(status, next_attempt_at);
