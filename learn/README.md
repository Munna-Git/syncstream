# Learn SyncStream

Short notes for understanding and defending this project. Each one explains
one idea in plain words, points at the exact code, and ends with the questions
an interviewer is likely to ask about it.

Read them in this order. Each arrives with the batch of code it explains.

| # | Note | Arrives with |
|---|---|---|
| 1 | [Dependencies and how the packages fit](01-dependencies.md) | Batch 1 |
| 2 | [Ordering and sync](02-ordering-and-sync.md) | Batch 2 |
| 3 | [The concurrency model](03-concurrency-model.md) | Batch 3 |
| 4 | [Backpressure and slow clients](04-backpressure.md) | Batch 3 |
| 5 | [Persistence and recovery](05-persistence-and-recovery.md) | Batch 4 |
| 6 | [The big picture: one edit, end to end](06-big-picture.md) | Batch 5 |
| 7 | [Interview questions](07-interview-questions.md) | Batch 5 |
| 8 | [Performance: measuring and cutting memory](08-performance.md) | Batch 6 |
| 9 | [Running several instances](09-multiple-instances.md) | Batch 7 |
| 10 | [Accounts and permissions](10-accounts-and-permissions.md) | Batch 8 |

## How to study a batch

1. Read the note for the batch first, then the code it points to.
2. Run the batch's tests: `go test -race ./...`. Then break something on
   purpose (change a `<` to `<=`, delete a line) and watch a test fail. If no
   test fails, you have found a gap in the tests.
3. Explain each file out loud in two sentences: what it does, and why it is
   built that way. If you cannot, reread that part.
4. Answer the questions at the end of the note without looking.

The one-sentence pitch to practise: *"SyncStream is a Go WebSocket server where
each room is a single goroutine that orders every edit, so all clients
converge; slow clients are isolated with bounded queues, and state is saved
to Postgres in the background as an op log plus snapshots."*
