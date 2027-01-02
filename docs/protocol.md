# SyncStream protocol

The contract between a browser and the server. The Go source of truth is
`internal/protocol/protocol.go`; keep the two in step.

## HTTP

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/token` | Body `{"room":"demo","name":"asha"}` → `{"token","expires_at","user","role"}`. Signed in: your username and your role in the room. Guest: `guest-<name>`, open rooms only (403 for private rooms). With `X-API-Key`: `{"user","room","role"}` for any user. |
| POST | `/api/signup` | `{"username","password"}` → 201 and a session cookie. 409 if taken. |
| POST | `/api/login` | `{"username","password"}` → 200 and a session cookie. 401 wrong password, 429 too many tries. |
| POST | `/api/logout` | Ends the session. 204. |
| GET | `/api/me` | `{"user": {...}}`, or `{"user": null}` when not signed in. |
| GET | `/api/rooms` | Rooms you own or were invited to, with your role. |
| POST | `/api/rooms` | `{"id","private"}` → 201; you are the owner. 409 if the room exists or was already used. |
| GET | `/api/rooms/{id}` | `{"id","private","owner","role"}`; 403 if you may not join. |
| GET | `/api/rooms/{id}/members` | Invited members (owner and members only). |
| PUT | `/api/rooms/{id}/members/{username}` | `{"role":"editor"|"viewer"}`; owner only. 204. |
| DELETE | `/api/rooms/{id}/members/{username}` | Owner only. 204. |
| GET | `/ws?room=…&token=…` | Upgrade to WebSocket. `room` only tells the proxy where to route; the server uses the room inside the token. |
| GET | `/healthz` | 200 while the process is alive. |
| GET | `/readyz` | 200 when accepting traffic and the database is reachable; 503 during shutdown. |
| GET | `/metrics` | Prometheus metrics. |
| GET | `/` | The web client. |

Every request that changes something must send `Content-Type: application/json`
(415 otherwise); this is part of the CSRF defence.

Names: `user` is 1–32 of `A–Z a–z 0–9 _ -`; names starting with `guest-` are reserved for guests. `room` is 1–64 of `a–z 0–9 -`,
not starting with `-`.

## WebSocket messages

Every message is one JSON object with a `type`.

### Client → server

| Type | Fields | When |
|---|---|---|
| `hello` | `session` (8–40 chars, random per page load), `last_seq` (0 if new) | First message, within 10 s |
| `op` | `client_seq` (starts at 1, increases), `op` | The user changed the board |
| `cursor` | `x`, `y` | Mouse moved; send at most 20 per second |

```json
{"type":"hello","session":"k3j9x0aa1b2c","last_seq":0}
{"type":"op","client_seq":12,"op":{"kind":"note.move","id":"n_7f3a","x":120,"y":300,"text":"","color":""}}
{"type":"cursor","x":512,"y":288}
```

### Server → client

| Type | Fields | Meaning |
|---|---|---|
| `welcome` | `you`, `seq`, `board`, `members` | Full state. Replace everything you had. `you.role` and each member's `role` are `owner`, `editor` or `viewer`. |
| `replay` | `you`, `seq`, `ops`, `members` | The ops you missed since your `last_seq`. Apply in order. |
| `op` | `seq`, `user`, `from`, `client_seq`, `op` | An accepted op. If `from` is your session, it is the echo of your own op `client_seq`. |
| `op_rejected` | `client_seq`, `reason` | Your op was not applied: `not_found`, `exists`, `board_full`, `invalid`, `forbidden` (you are a viewer). |
| `presence` | `members` (with `cursor` when known) | Latest cursors, at most every 50 ms. |
| `user_joined` / `user_left` | `member` | Someone came or went. |
| `reconnect` | `after_ms` | The server is restarting; reconnect after this delay. |

```json
{"type":"op","seq":1043,"user":"asha","from":"k3j9x0aa1b2c","client_seq":12,
 "op":{"kind":"note.move","id":"n_7f3a","x":120,"y":300,"text":"","color":""}}
```

## Ops

| Kind | Uses | Fails with |
|---|---|---|
| `note.create` | `id`, `x`, `y`, `text`, `color` | `exists`, `board_full` |
| `note.move` | `id`, `x`, `y` | `not_found` |
| `note.edit` | `id`, `text` (replaces the whole text) | `not_found` |
| `note.delete` | `id` | `not_found` |

`id`: 1–40 of `A–Z a–z 0–9 _ -`, chosen by the client. Coordinates: finite,
within ±10,000. Text: at most 500 characters. Colors: yellow, pink, blue,
green, purple, orange.

Ops are designed to be safe to send twice: a second create or delete is
rejected, a second move or edit changes nothing.

## Client rules

1. Keep `confirmed` (server board) and `pending` (your unacknowledged ops).
   Show `confirmed` with `pending` applied on top.
2. Apply server ops strictly in `seq` order. If `seq` is not `last_seq + 1`,
   close and reconnect; the server will send what you missed.
3. Remove a pending op when its echo arrives (`from` = your session and the
   same `client_seq`) or when it is rejected.
4. After `welcome` or `replay`, send any still-pending ops again.

## Close codes

| Code | Meaning | What the client should do |
|---|---|---|
| 1000 | Normal close | Nothing |
| 1012 | Server restarting | Reconnect after `after_ms` from the `reconnect` message |
| 1013 | Room temporarily unavailable (for example, moving between server instances) | Reconnect with backoff |
| 4001 | Token invalid or expired | Get a new token, reconnect |
| 4002 | Protocol violation | Stop; this is a bug in the client |
| 4003 | Replaced by a newer connection from the same page | Nothing; the newer connection is active |
| 4008 | Too slow to keep up | Reconnect with backoff; you will get a replay |
| 4013 | Room full | Stop and tell the user |
| 4029 | Too many messages | Reconnect with backoff, send less |
