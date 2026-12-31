-- Which server instance runs each room (see package lease).
-- epoch only ever increases: every change of owner adds one, and every write
-- checks it, so a server that lost the room can no longer write ("fencing").
CREATE TABLE room_leases (
    room_id    TEXT        PRIMARY KEY,
    owner      TEXT        NOT NULL,
    epoch      BIGINT      NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    wanted_by  TEXT                    -- an instance that asked for the room while it was held
);
