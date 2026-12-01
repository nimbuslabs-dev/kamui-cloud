ALTER TABLE builds ADD COLUMN source_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE builds ADD COLUMN webhook_delivery TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX builds_webhook_delivery ON builds (webhook_delivery) WHERE webhook_delivery <> '';
