-- M3: trash. See docs/design.md §5.2 and §6.7.

-- +goose Up
-- Entries removed by one DeleteFile share the journal seq of its top
-- entry, so a deleted folder is restored together with its contents.
ALTER TABLE files ADD COLUMN deleted_seq BIGINT;

-- The trash lists recent deletes of a namespace, newest first.
CREATE INDEX files_trash ON files (ns_id, deleted_at DESC) WHERE is_deleted;

-- Deleted entries at a path, for restoring missing parent folders.
CREATE INDEX files_deleted_path ON files (ns_id, path_lower) WHERE is_deleted;

-- The entries of one delete batch.
CREATE INDEX files_deleted_batch ON files (ns_id, deleted_seq) WHERE is_deleted;

-- +goose Down
DROP INDEX files_deleted_batch;
DROP INDEX files_deleted_path;
DROP INDEX files_trash;
ALTER TABLE files DROP COLUMN deleted_seq;
