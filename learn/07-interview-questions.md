# Interview questions

Short answers to practise out loud. Each points to where to look if you need
more. Aim to answer in 30–60 seconds without notes.

## Design

**Why WebSockets and not HTTP polling?** Both sides can send at any time over
one long-lived connection, so updates arrive in milliseconds with no repeated
request overhead. Polling adds latency and load proportional to the poll rate.

**Why server ordering and not CRDTs?** Clients are online, so one central order
is enough and much simpler: determinism plus the same order gives the same
board. CRDTs buy offline editing at the cost of complexity and growing
metadata. *(02-ordering-and-sync.md)*

**Why one goroutine per room?** All room state has one owner, so no locks, and
the inbox order is the edit order. Cost: one room is limited to one core.
*(03-concurrency-model.md)*

**Why two goroutines per connection?** A write stuck on a slow network must not
stop us reading, and the library allows one reader and one writer at a time.

**Why save to the database asynchronously?** Keeps database latency off every
edit. Cost: a crash can lose about a second; a graceful restart loses nothing.
*(05-persistence-and-recovery.md)*

## Scenarios

**One client in a room of 500 is on 3G.** Its 256-message queue fills, the room
disconnects it with 4008, everyone else is untouched. It reconnects with its
last seq and gets a replay. Presence never causes this because that lane holds
only the newest message. *(04-backpressure.md)*

**Two people move the same note at the same time.** Both see their own move
first (optimistic). The room orders them, say 41 then 42. Everyone applies 41
then 42, so the note ends where the second move put it, on every screen.

**The Wi-Fi drops without a close frame.** The server pings every 30 s. No pong
within 60 s, the read deadline fails, the connection is cleaned up and others
get `user_left`. If the same page reconnects sooner, the new connection
replaces the ghost at once (same session ID, close 4003).

**You deploy a new version.** SIGTERM → not ready → each room sends
`reconnect` with a random 0.5–3 s delay, saves, closes sockets with 1012 →
HTTP server stops. Clients come back spread out and replay what they missed.

**The database goes down for ten minutes.** Editing continues from memory.
Writes retry with backoff. If more than 10,000 ops pile up, they are replaced
by a snapshot. Rooms that are not loaded yet cannot open (1013).

**The server crashes.** Up to ~1 s of ops lost. Clients ahead of the server get
a full `welcome` and reset to the server's state.

**A client sends garbage, or floods.** Validation closes it with 4002; the token
bucket closes floods with 4029; messages over 16 KB are refused.

## Security

**How are passwords stored?** PBKDF2-HMAC-SHA256 with 600,000 iterations and a
random salt per password, in Go's standard library. Slow on purpose: harmless
for one login, very slow for guessing from a stolen database.
*(10-accounts-and-permissions.md)*

**How do you stop a viewer from editing?** The gateway puts the role in the
signed room token, and the room rejects viewers' ops. The page hides the
buttons too, but the server never trusts the page.

**What about CSRF?** The session cookie is `SameSite=Lax`, and every change
requires a JSON content type, which a form on another site cannot send.

## Scaling

**How far does one instance go?** Measured: ~1,000 connections at p99 42 ms on
2 shared cores; see `docs/benchmarks.md`. Memory is about 50–100 KB per
connection, mostly WebSocket buffers.

**How do you run several instances?** Caddy hashes the room name so a room's
connections reach one instance, and a lease in Postgres guarantees only one
instance can own a room. Every write checks the lease's epoch (a fencing
token), so an instance that lost the room cannot corrupt it. A returning
instance asks for its rooms back and the owner hands them over.
*(09-multiple-instances.md)*

**What would you optimise next?** Memory per connection (shared write buffer
pool), and sending only changed cursors instead of the full presence list.

## Testing

**How do you know clients converge?** Unit test that the same ops give the same
board; a concurrent test where 8 clients send conflicting ops under the race
detector and all end with identical boards; an end-to-end browser test.

**How do you test the database code?** One contract test suite runs against
both the in-memory store and real Postgres (in CI as a service container).

**How do you test slow clients?** A room test with a client that never reads,
plus the load generator with clients that read slowly through a tiny socket
buffer.

## Honest limitations

Whole-text replacement for concurrent typing in one note; one instance per
room; about a second of loss on a crash; role changes apply on reconnect. Each is a deliberate
scope decision with a known next step. Saying this confidently is a strength.
