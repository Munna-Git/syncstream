# Ordering and sync

**Problem:** Asha and Ben move the same note at the same moment. Each browser
sees its own move first. How do both end up showing the same position?

## The answer in three parts

### 1. The board is deterministic

`internal/board/board.go`: `Apply(seq, op)` uses no clock, no randomness, no
network. Same starting board + same ops in the same order = same result,
always. `TestDeterminism` checks this with 2,000 random ops.

### 2. The server picks one order

The room goroutine handles ops one at a time. Each accepted op gets
`seq = board.Seq + 1` (`room.go: applyOp`). That number *is* the order. Every
client applies ops strictly by seq. Determinism + same order = same board.

If Asha's move arrives first it gets seq 41, Ben's gets 42, and everyone ends
with Ben's position. The rule is "last in sequence order wins", per note.

`Apply` is all-or-nothing: a rejected op (for example, moving a deleted note)
changes nothing and uses no seq. `Apply` also refuses a seq that is not
exactly the next one, which turns a bug into an error instead of silent corruption.

### 3. The browser stays snappy with optimistic updates

Waiting for the server before showing your own drag would feel laggy. So the
page (`web/static/app.js`) keeps two things:

- `confirmed`: the board exactly as the server ordered it
- `pending`: your own ops the server has not echoed back yet

It shows `confirmed` with `pending` applied on top. When the server's echo of
your op arrives (`from` = your session, same `client_seq`), it moves from
pending to confirmed. If it is rejected, it disappears and the view snaps back.
If someone else's op lands first, your pending op is simply re-applied on top
of it: a simple version of "rebase".

If the page ever sees a gap (seq 45 after 43), it does not guess. It
reconnects and the server sends exactly the missing ops.

## Idempotency: why re-sending is safe

After a reconnect the page re-sends its pending ops, because it cannot know
whether they arrived. That is safe only because ops are idempotent by design:
a second `create` of the same ID is rejected as `exists`, a second `delete` as
`not_found`, and repeating a `move` or `edit` sets the same value again.

## Why not CRDTs?

CRDTs (conflict-free replicated data types) let replicas merge edits in any
order without a central server, which enables offline editing. They are also
much harder to build correctly and carry growing metadata. SyncStream's clients
are online, so a central order is simpler and sufficient. See
`docs/decisions/0001-server-ordering.md`.

## Limits worth admitting

- Two people typing in the same note: whole-text replacement, so the later
  edit wins. Character-level merging would need a text CRDT or OT.
- A stale re-sent move after a reconnect can overwrite someone's newer move.
  Rare, and visible, but real.

## Questions to answer without notes

1. Two clients move the same note at once. Walk through what each sees.
2. Why must `board.Apply` never read the clock?
3. What is an optimistic update, and what happens when the server rejects one?
4. Why is it safe to re-send pending ops after reconnecting?
5. When would you choose CRDTs instead?
