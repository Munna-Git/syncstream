# The big picture: one edit, end to end

Follow one drag of one sticky note through every layer. If you can tell this
story with file names, you understand the project.

## 0. Getting connected

1. The page posts `{user, room}` to `/api/token` (`gateway.go: handleToken`).
   The server signs `{user, room, expiry}` with HMAC-SHA256 (`auth/token.go`).
2. The page opens `/ws?token=…`. The gateway checks the signature and expiry,
   upgrades to a WebSocket, and creates a `Client` (`gateway.go: handleWebSocket`).
3. `Client.Serve` starts writePump and runs readPump. The first message must be
   `hello {session, last_seq}`.
4. `Hub.Join` finds or creates the room. A new room loads from Postgres first.
5. The room sends `welcome` (full board) or `replay` (missed ops), and tells
   others `user_joined`.

## 1. Asha drags a note

`app.js: onDrag` moves the note on her screen immediately, adds a `note.move`
op to `pending`, and sends:

```json
{"type":"op","client_seq":7,"op":{"kind":"note.move","id":"n1","x":300,"y":200}}
```

## 2. The server reads it

readPump (`client.go`) reads the frame, resets the heartbeat deadline, checks
the rate limit, and decodes and validates the JSON (`protocol.DecodeInbound`,
`board.Op.Validate`). This all happens in Asha's own goroutine, in parallel
with every other connection. Then it puts the op in the room's inbox.

## 3. The room orders it

The room goroutine (`room.go: applyOp`) calls `board.Apply(seq 42, op)`. It
succeeds, so the op becomes `SeqOp{Seq: 42, User: "asha", From: <session>, ClientSeq: 7}`.
The room adds it to its history (for future replays) and its pending-save
list, encodes the broadcast **once**, and pushes the same bytes into every
member's reliable queue without waiting.

## 4. Everyone receives it

Each member's writePump takes the message off its queue and writes it to the
socket. Ben's page sees seq 42 = his last seq + 1, applies it, and the note
moves. Asha's page sees `from` = her session and `client_seq` = 7: that is the
acknowledgement, so the op moves from pending to confirmed.

## 5. It gets saved

Within a second, the room hands op 42 (with others) to its persister, which
inserts them into `room_ops` in one statement. Every 200 ops, a snapshot of
the whole board goes into `room_snapshots`.

## 6. Meanwhile, cursors

Asha's mouse moves send `cursor` messages. The room stores the latest
position and, every 50 ms, sends one `presence` message to everyone through
the single-slot ephemeral lane.

## What could go wrong along the way

| Step | Problem | Handled by |
|---|---|---|
| 0 | Token expired | Close 4001, page fetches a new one |
| 2 | Flood of messages | Token bucket, close 4029 |
| 3 | Note was deleted meanwhile | `op_rejected` to Asha only; her view snaps back |
| 4 | Ben's network is slow | His queue fills, he is disconnected (4008), reconnects, replays |
| 4 | Ben's Wi-Fi drops silently | No pong for 60 s, connection cleaned up |
| 5 | Postgres is slow | Persister retries; editing continues |
| any | Server deploy | Save, `reconnect`, close 1012, everyone resumes from their last seq |

## Questions to answer without notes

1. Walk through a single edit from mouse to database, naming each goroutine.
2. Where is the op validated, and why there?
3. How does Asha know her op was accepted?
4. Why encode the broadcast once?
5. What does the client do if it sees seq 44 right after 42?
