# Dependencies and how the packages fit

"Dependency" means two different things in this project. Both come up in interviews.

## 1. External dependencies (other people's code)

Go modules are declared in `go.mod`. `go.sum` records a cryptographic hash of
each module, so a download that was tampered with is rejected. SyncStream has only
two external modules, on purpose:

| Module | Why we need it | Why this one |
|---|---|---|
| `github.com/gorilla/websocket` | Go's standard library has no WebSocket server | The most widely used Go WebSocket library; every tutorial uses it; no dependencies of its own |
| `github.com/lib/pq` | A PostgreSQL driver for the standard `database/sql` package | Zero dependencies of its own. `pgx` is the modern, faster alternative; switching changes one file (`internal/store/postgres.go`) |

Everything else is the standard library: HTTP server and router (`net/http`),
JSON, HMAC signing (`crypto/hmac`), structured logs (`log/slog`), embedding the
web page into the binary (`embed`). Fewer dependencies means fewer security
updates, faster builds, and nothing you cannot explain.

Things deliberately *not* used, and what to say if asked:

- **Prometheus client library:** `internal/metrics` is about 100 lines that
  produce the same text format. Fine for a dozen counters; use the real
  library once you need histograms and labels.
- **A web framework (Gin, Echo):** Go 1.22's `ServeMux` understands
  `POST /api/token` style patterns, which is all we need.
- **An ORM:** the SQL is short and worth seeing directly.

Commands you will use: `go get module@version` adds or changes a dependency,
`go mod tidy` removes unused ones and fills in `go.sum`, `go mod download`
fetches everything.

## 2. Internal dependencies (which package imports which)

Arrows mean "imports". There are no cycles, and Go would refuse to compile if
there were.

```
cmd/server ─▶ config, accounts, auth, store, realtime, gateway, web
gateway    ─▶ accounts, auth, metrics, protocol, realtime
accounts   ─▶ auth
realtime   ─▶ board, protocol, metrics, lease   (NOT store)
store      ─▶ board, lease, accounts (its types and errors)
protocol   ─▶ board
board, auth, config, metrics, lease ─▶ standard library only
```

Rules behind this shape:

- **Pure logic at the bottom.** `board` knows nothing about networks or
  databases, so it is trivial to test and reason about.
- **Dependency inversion.** `realtime` needs storage, but it does not import
  `store`. Instead it declares what it needs, in `internal/realtime/store.go`:

  ```go
  type Store interface {
      LoadRoom(ctx, roomID) (*board.Board, []board.SeqOp, error)
      AppendOps(ctx, roomID, ops) error
      SaveSnapshot(ctx, roomID, seq, boardJSON) error
  }
  ```

  Go interfaces are satisfied implicitly: `store.Memory` and `store.Postgres`
  never mention `realtime.Store`, they just have those three methods. So tests
  pass a `Memory`, production passes a `Postgres`, and `realtime` never
  changes. The interface lives with the code that *uses* it; that is the Go
  convention ("accept interfaces, return structs").
- **`cmd/server` wires everything together.** It is the only place that knows
  about every package. This is sometimes called the composition root.
- **`internal/`** means no other Go module can import these packages. They are
  free to change without breaking anyone.

## Questions to answer without notes

1. Why does `realtime` not import `store`? What would break if it did?
2. Where is the `Store` interface defined, and why there?
3. What does `go.sum` protect against?
4. Why `database/sql` + `lib/pq` instead of `pgx`? When would you switch?
5. Why no web framework?
