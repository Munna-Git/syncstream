# 0001: The server orders all edits

**Status:** accepted

## Context

When two people edit at once, every client must still end up with the same
board. The two standard approaches are a central sequencer and CRDTs
(data structures whose merges always agree, with no central order).

## Decision

The room goroutine gives every accepted op the next sequence number. Clients
apply ops in that order. A client shows its own unconfirmed ops on top of the
confirmed board until the server echoes them back.

## Consequences

- Convergence follows from one simple fact: the board is deterministic, and
  everyone applies the same ops in the same order.
- Conflicts resolve as "last op in sequence order wins" for each note.
- Clients must be online to have their edits ordered. No offline editing.
- The room is a single point of ordering, so one room cannot be split across
  servers without extra work.
- CRDTs would allow offline editing and peer-to-peer sync, but are much harder
  to implement correctly and need tombstones and metadata that grow over time.
  If character-level text merging is needed later, a CRDT can be used for just
  that field.
