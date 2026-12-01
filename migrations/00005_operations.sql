-- M5a: operations. See docs/design.md §5.2, §5.3, §8.1, §9.1 and §10.3.

-- +goose Up
-- ListDevices shows when a device was added.
ALTER TABLE devices ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT now();
CREATE INDEX devices_user ON devices (user_id);
-- Revocations still covered by live access tokens are loaded at startup.
CREATE INDEX devices_revoked ON devices (revoked_at) WHERE revoked_at IS NOT NULL;

-- A cursor below the floor may name revisions the worker deleted: the
-- client must resync (design.md §5.3).
ALTER TABLE namespaces ADD COLUMN journal_floor BIGINT NOT NULL DEFAULT 0;
-- Set when a shared namespace is unshared (design.md §8.1).
ALTER TABLE namespaces ADD COLUMN unshared_at TIMESTAMPTZ;

-- zero_since of a pending block is when its row was created, so GC can
-- drop blocks that were never committed (design.md §10.3).
UPDATE blocks SET zero_since = now() WHERE state = 'pending' AND zero_since IS NULL;

-- +goose Down
DROP INDEX devices_revoked;
DROP INDEX devices_user;
ALTER TABLE namespaces DROP COLUMN unshared_at;
ALTER TABLE namespaces DROP COLUMN journal_floor;
ALTER TABLE devices DROP COLUMN created_at;
