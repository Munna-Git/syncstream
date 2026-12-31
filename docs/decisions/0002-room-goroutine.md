# 0002: One goroutine owns each room

**Status:** accepted

## Context

A room's board, member list and cursors are read and changed by many
connections at once. That shared state must be protected.

## Decision

Each room runs one goroutine that owns all its data. Connections send it
requests on channels (`join`, `leave`, `inbox`, `stop`) and it handles them one
at a time. This is the actor pattern, which Go's proverb sums up as "do not
communicate by sharing memory; share memory by communicating".

## Consequences

- No locks around room data, so no lock contention and no deadlocks between rooms.
- The order in which the room reads its inbox *is* the order of edits, so
  sequencing needs no extra machinery.
- The room goroutine must never block. Every send it makes is non-blocking
  (client queues, persister); slow work is done elsewhere (decoding in
  readPump, writing in writePump, saving in the persister).
- One room can use at most one CPU core. Rooms of up to about 50 people are far
  below that limit; different rooms run in parallel.
- The hub still needs a mutex, but only for the map of rooms, held briefly.
