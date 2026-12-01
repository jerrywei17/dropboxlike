-- M5c: share invitations and the OAuth2 Device Authorization Grant.
-- See docs/design.md §8.1 and §9.2.

-- +goose Up
-- A pending invitation is not a membership: role checks only read
-- namespace_members, so an invite grants no access.
CREATE TABLE namespace_invites (
    ns_id      BIGINT NOT NULL REFERENCES namespaces,
    user_id    BIGINT NOT NULL REFERENCES users,
    role       TEXT NOT NULL,
    invited_by BIGINT NOT NULL REFERENCES users,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ns_id, user_id)
);
CREATE INDEX namespace_invites_user ON namespace_invites (user_id);

-- Only the SHA-256 of the device code is stored.
CREATE TABLE device_authorizations (
    device_code_hash BYTEA PRIMARY KEY,
    user_code        TEXT NOT NULL UNIQUE,
    device_name      TEXT NOT NULL,
    platform         TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,
    last_poll_at     TIMESTAMPTZ,
    approved_by      BIGINT REFERENCES users,
    denied_at        TIMESTAMPTZ,
    device_id        UUID
);
CREATE INDEX device_authorizations_expires ON device_authorizations (expires_at);

-- +goose Down
DROP TABLE device_authorizations;
DROP TABLE namespace_invites;
