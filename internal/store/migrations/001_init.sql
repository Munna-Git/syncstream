-- Rooms that have ever saved anything.
CREATE TABLE rooms (
    id         TEXT        PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Every accepted operation. The primary key (room_id, seq) makes a duplicate
-- sequence number impossible, and lets a retried insert be ignored safely.
CREATE TABLE room_ops (
    room_id    TEXT        NOT NULL REFERENCES rooms (id),
    seq        BIGINT      NOT NULL,
    user_name  TEXT        NOT NULL,
    session    TEXT        NOT NULL,
    client_seq BIGINT      NOT NULL,
    op         JSONB       NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (room_id, seq)
);

-- Full copies of a board at a point in time. Loading a room reads the newest
-- one, then the ops with a higher seq.
CREATE TABLE room_snapshots (
    room_id    TEXT        NOT NULL REFERENCES rooms (id),
    seq        BIGINT      NOT NULL,
    board      JSONB       NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (room_id, seq)
);
