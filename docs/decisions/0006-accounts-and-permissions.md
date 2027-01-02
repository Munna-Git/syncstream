# 0006: Accounts, database sessions, and roles carried in the room token

**Status:** accepted

## Context

Until now anyone could join any room under any name. Real use needs private
rooms, people who may only look, and names that cannot be impersonated,
without making the public demo harder to try.

## Decision

- **Accounts:** username + password. Usernames are unique ignoring case
  (a unique index on `lower(username)`, so two racing sign-ups cannot both
  win). The `guest-` prefix is reserved for guests.
- **Password hashing:** PBKDF2-HMAC-SHA256, 600,000 iterations, random 16-byte
  salt, stored as `pbkdf2-sha256$iterations$salt$key`. It is in Go's standard
  library (`crypto/pbkdf2`); bcrypt and argon2 resist GPU attacks better but
  need `golang.org/x/crypto`. One hash takes about 90 ms on the test machine.
  Login against an unknown username still runs a hash, and returns the same
  error as a wrong password, so neither timing nor messages reveal which
  usernames exist.
- **Sessions:** a random 32-byte token in an `HttpOnly`, `SameSite=Lax`
  cookie (`Secure` over HTTPS). The database stores only its SHA-256, so a
  leaked database holds no usable sessions. Sessions live in the database
  rather than in a signed cookie, so logging out really ends them.
- **CSRF:** `SameSite=Lax` plus requiring `Content-Type: application/json` on
  every state change (a form on another site cannot send that).
- **Login rate limit:** a token bucket per client IP (10 attempts, then one per
  6 s). Behind our proxy the IP comes from the last `X-Forwarded-For` entry,
  only when `SYNCSTREAM_TRUST_PROXY=true`.
- **Rooms and roles:** a signed-in user can create a room that nobody has used
  yet, public or private, and becomes its owner. The owner invites users as
  `editor` or `viewer`. Rules: an unowned room is open to all (as before);
  an owned public room lets anyone edit, members keep their role; a private
  room admits only the owner and members, never guests.
- **Enforcement:** the gateway decides the role when it issues the room token,
  and the token carries it (signed, so it cannot be changed). The room rejects
  ops from viewers with `op_rejected: forbidden`. The page hides editing for
  viewers only for convenience; the server never trusts the page.
- **Guests** stay: `guest-<name>`, open rooms only, so the demo is still one
  click. `SYNCSTREAM_ALLOW_GUESTS=false` turns them off.

## Consequences

- Permission checks cost nothing on the hot path: they happen once per
  connection, when the token is issued, not on every op.
- A role change or removal applies at the member's next connection (tokens
  last 60 s; an open connection keeps its role until it reconnects). Kicking
  live connections on removal is future work.
- An existing open room cannot be claimed, so nobody can take over a room
  other people are using.
- Accounts are stored next to rooms in Postgres, with the same in-memory
  implementation for tests, checked by the same contract tests.
