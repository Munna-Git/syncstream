-- Accounts, sessions and room permissions.

CREATE TABLE users (
    id            BIGSERIAL   PRIMARY KEY,
    username      TEXT        NOT NULL,
    password_hash TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- "Asha" and "asha" are the same account.
CREATE UNIQUE INDEX users_username_lower ON users (lower(username));

-- Only a hash of each session token is stored, so a leaked database does not
-- contain sessions anyone can use.
CREATE TABLE sessions (
    token_hash BYTEA       PRIMARY KEY,
    user_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX sessions_user ON sessions (user_id);

-- A room with no owner is open to everyone, as before accounts existed.
ALTER TABLE rooms
    ADD COLUMN owner_id BIGINT  REFERENCES users (id),
    ADD COLUMN private  BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE room_members (
    room_id TEXT   NOT NULL REFERENCES rooms (id),
    user_id BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role    TEXT   NOT NULL CHECK (role IN ('editor', 'viewer')),
    PRIMARY KEY (room_id, user_id)
);
CREATE INDEX room_members_user ON room_members (user_id);
