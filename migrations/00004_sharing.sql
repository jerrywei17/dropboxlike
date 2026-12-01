-- M4: shared folders. See docs/design.md §5.2 and §8.1.

-- +goose Up
-- Shared namespaces remember the shared folder's name: the default mount
-- name of new members.
ALTER TABLE namespaces ADD COLUMN name TEXT;

-- A mount point is a files row in a member's root namespace: is_dir, no
-- revisions, mount_ns_id = the mounted namespace. It replaces mount_path.
ALTER TABLE files ADD COLUMN mount_ns_id BIGINT;
ALTER TABLE namespace_members DROP COLUMN mount_path;

-- At most one live mount of a namespace per member.
CREATE UNIQUE INDEX files_mount ON files (ns_id, mount_ns_id)
    WHERE mount_ns_id IS NOT NULL AND NOT is_deleted;

-- ListNamespaces: the namespaces of a user.
CREATE INDEX namespace_members_user ON namespace_members (user_id);

-- +goose Down
DROP INDEX namespace_members_user;
DROP INDEX files_mount;
ALTER TABLE namespace_members ADD COLUMN mount_path TEXT;
ALTER TABLE files DROP COLUMN mount_ns_id;
ALTER TABLE namespaces DROP COLUMN name;
