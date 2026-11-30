-- Initial metadata schema. See docs/design.md §5.2.
-- Only PostgreSQL features available on Cloud SQL are used (no extensions).

-- +goose Up
CREATE TABLE users (
    user_id        BIGSERIAL PRIMARY KEY,
    email          TEXT UNIQUE NOT NULL,
    password_hash  TEXT NOT NULL,          -- argon2id
    root_ns_id     BIGINT NOT NULL,
    quota_bytes    BIGINT NOT NULL,
    used_bytes     BIGINT NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE devices (
    device_id      UUID PRIMARY KEY,
    user_id        BIGINT NOT NULL REFERENCES users,
    name           TEXT NOT NULL,          -- used for conflict-copy names
    platform       TEXT NOT NULL,          -- windows / macos / linux / web
    last_seen_at   TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ
);

CREATE TABLE namespaces (
    ns_id          BIGSERIAL PRIMARY KEY,
    kind           TEXT NOT NULL CHECK (kind IN ('root', 'shared')),
    owner_id       BIGINT NOT NULL REFERENCES users,
    next_seq       BIGINT NOT NULL DEFAULT 1   -- journal sequence generator
);

CREATE TABLE namespace_members (
    ns_id          BIGINT REFERENCES namespaces,
    user_id        BIGINT REFERENCES users,
    role           TEXT NOT NULL CHECK (role IN ('owner', 'editor', 'viewer')),
    mount_path     TEXT,                   -- mount point under the member's root
    PRIMARY KEY (ns_id, user_id)
);

-- The three large tables are hash-partitioned by ns_id (64 partitions).
CREATE TABLE files (
    ns_id          BIGINT NOT NULL,
    file_id        UUID NOT NULL,          -- stable across renames
    path           TEXT NOT NULL,          -- NFC-normalized
    path_lower     TEXT NOT NULL,          -- case-insensitive uniqueness
    is_dir         BOOLEAN NOT NULL,
    latest_rev     BIGINT,
    is_deleted     BOOLEAN NOT NULL DEFAULT false,
    deleted_at     TIMESTAMPTZ,
    PRIMARY KEY (ns_id, file_id)
) PARTITION BY HASH (ns_id);

CREATE UNIQUE INDEX files_live_path
    ON files (ns_id, path_lower) WHERE NOT is_deleted;

CREATE TABLE file_revisions (
    ns_id          BIGINT NOT NULL,
    file_id        UUID NOT NULL,
    rev            BIGINT NOT NULL,        -- = journal seq that produced it
    size           BIGINT NOT NULL,
    content_hash   BYTEA NOT NULL,
    blocklist      BYTEA[] NOT NULL,
    block_owner_id BIGINT NOT NULL,        -- dedup scope of blocklist (committer's user_id)
    client_mtime   TIMESTAMPTZ,            -- display only, never used for ordering
    device_id      UUID,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ns_id, file_id, rev)
) PARTITION BY HASH (ns_id);

CREATE TABLE journal (
    ns_id          BIGINT NOT NULL,
    seq            BIGINT NOT NULL,
    file_id        UUID NOT NULL,
    op             TEXT NOT NULL CHECK (op IN ('add', 'modify', 'delete', 'move', 'restore')),
    path           TEXT NOT NULL,          -- path after the operation
    old_path       TEXT,                   -- previous path for moves
    rev            BIGINT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ns_id, seq)
) PARTITION BY HASH (ns_id);

-- +goose StatementBegin
DO $$
BEGIN
    FOR i IN 0..63 LOOP
        EXECUTE format('CREATE TABLE files_p%s PARTITION OF files FOR VALUES WITH (MODULUS 64, REMAINDER %s)', i, i);
        EXECUTE format('CREATE TABLE file_revisions_p%s PARTITION OF file_revisions FOR VALUES WITH (MODULUS 64, REMAINDER %s)', i, i);
        EXECUTE format('CREATE TABLE journal_p%s PARTITION OF journal FOR VALUES WITH (MODULUS 64, REMAINDER %s)', i, i);
    END LOOP;
END
$$;
-- +goose StatementEnd

-- Per-user dedup: the same hash has one row per owning user (design.md §4.2).
CREATE TABLE blocks (
    user_id        BIGINT NOT NULL,        -- owner (uploader)
    hash           BYTEA NOT NULL,         -- SHA-256 of uncompressed content
    size           INT NOT NULL,
    stored_size    INT NOT NULL,           -- after compression
    refcount       BIGINT NOT NULL DEFAULT 0,
    state          TEXT NOT NULL CHECK (state IN ('pending', 'committed', 'gc_candidate')),
    zero_since     TIMESTAMPTZ,            -- when refcount hit zero, for delayed GC
    PRIMARY KEY (user_id, hash)
);

CREATE INDEX blocks_gc ON blocks (state, zero_since) WHERE state <> 'committed';

-- +goose Down
DROP TABLE blocks;
DROP TABLE journal;
DROP TABLE file_revisions;
DROP TABLE files;
DROP TABLE namespace_members;
DROP TABLE namespaces;
DROP TABLE devices;
DROP TABLE users;
