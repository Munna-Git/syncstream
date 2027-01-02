# Accounts and permissions

**Goal:** private rooms, people who can only watch, and names nobody can fake,
while the public demo stays one click for guests.

## Who are you? (`internal/accounts`, `gateway/accounts.go`)

**Passwords** (`accounts/password.go`). Never stored, only a hash:

```
pbkdf2-sha256$600000$<random salt>$<derived key>
```

- **Slow on purpose:** 600,000 rounds of SHA-256 (about 90 ms). Harmless for
  one login, painful for an attacker trying billions of guesses from a stolen
  database.
- **Random salt per password:** two people with the same password get
  different hashes, so precomputed tables are useless.
- **Iteration count stored in the hash:** it can be raised later without
  breaking existing passwords.
- **Constant-time comparison**, and a login with an unknown username still
  runs a hash and returns the same error as a wrong password. So neither the
  timing nor the message reveals which usernames exist.
- Why PBKDF2 and not bcrypt or argon2? It is in Go's standard library; the
  other two need an extra module. argon2 is the stronger choice against GPU
  attacks, and is an easy swap later because the hash says which algorithm made it.

**Sessions.** Logging in creates a random 32-byte token, sent as a cookie:

| Cookie setting | Why |
|---|---|
| `HttpOnly` | page JavaScript cannot read it, so an XSS bug cannot steal it |
| `SameSite=Lax` | not sent on cross-site POSTs (CSRF defence) |
| `Secure` (on HTTPS) | never sent over plain HTTP |

The database stores only the token's SHA-256. Because sessions live in the
database (not in a signed cookie), logging out deletes them for real.

**CSRF** (another website making your browser act for you): besides
`SameSite`, every change requires `Content-Type: application/json`, which a
plain HTML form on another site cannot send (`requireJSON`).

**Brute force:** 10 login attempts per IP, then one every 6 seconds
(`ipLimiter`). Behind Caddy the real IP is the last `X-Forwarded-For` entry,
the one our own proxy added, trusted only with `SYNCSTREAM_TRUST_PROXY=true`.

## What may you do? (roles)

| Room | Owner | Invited editor | Invited viewer | Anyone else signed in | Guest |
|---|---|---|---|---|---|
| Nobody owns it (never created) | n/a | editor | editor | editor | editor |
| Public, owned | owner | editor | viewer | editor | editor |
| Private | owner | editor | viewer | refused | refused |

All of it is in one function, `accounts.Service.RoleIn`, with a test row per
cell (`TestRoles`).

## Where is it enforced?

1. **When the token is issued** (`gateway.handleToken`): the gateway asks
   `RoleIn` and puts the role inside the signed room token. No access, no token.
2. **In the room, on every op** (`room.go: applyOp`): an op from a viewer is
   rejected with `forbidden`. The page also hides editing for viewers, but
   that is only convenience: a viewer who edits the JavaScript still cannot
   change the board.

Checking once per connection keeps permissions off the hot path: no database
query per op. The cost: if the owner changes someone's role, it applies when
that person next connects.

## Rooms cannot be stolen

You can only create a room nobody has used yet (`CreateRoom` fails with
`ErrRoomExists` otherwise). Otherwise someone could "create" a busy public
room as private and lock everyone else out.

## Questions to answer without notes

1. How are passwords stored, and why is hashing slow on purpose?
2. Why store a hash of the session token instead of the token?
3. What stops another website from making a signed-in user's browser create rooms?
4. Where are roles enforced, and why is hiding the buttons not enough?
5. Why check permissions when issuing the token rather than on every op? What is the trade-off?
6. Why can't a user "create" a public room that others are already using?
