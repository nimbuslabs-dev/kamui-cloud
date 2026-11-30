-- Empty blob_key preserves the original path for existing and restored rows.
ALTER TABLE objects ADD COLUMN blob_key TEXT NOT NULL DEFAULT '';

-- Includes both unpublished writes and superseded blobs awaiting deletion.
CREATE TABLE object_blob_cleanup (
    blob_key TEXT PRIMARY KEY,
    due_at INTEGER NOT NULL
);
CREATE INDEX object_blob_cleanup_due ON object_blob_cleanup (due_at);
