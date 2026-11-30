-- M1: refresh tokens and the subtree index. See docs/design.md §5.2.

-- +goose Up
-- Only the SHA-256 of a refresh token is stored. Tokens rotate on use; a
-- rotated token presented again is treated as stolen and revokes the device.
CREATE TABLE refresh_tokens (
    token_hash     BYTEA PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users,
    device_id      UUID NOT NULL REFERENCES devices,
    expires_at     TIMESTAMPTZ NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_at     TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ
);

CREATE INDEX refresh_tokens_device ON refresh_tokens (device_id);

-- Byte-order index for subtree range scans: the descendants of /a/b are
-- [ '/a/b/', '/a/b0' ) because '0' is the byte right after '/'.
CREATE INDEX files_live_path_c
    ON files (ns_id, path_lower COLLATE "C") WHERE NOT is_deleted;

-- Block sizes, parallel to blocklist, so downloads know every block's
-- offset up front (design.md §6.6 FileEntry.blocks).
ALTER TABLE file_revisions ADD COLUMN block_sizes INTEGER[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE file_revisions DROP COLUMN block_sizes;
DROP INDEX files_live_path_c;
DROP TABLE refresh_tokens;
