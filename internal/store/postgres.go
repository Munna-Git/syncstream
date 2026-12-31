package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq" // registers the "postgres" driver with database/sql

	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/lease"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Postgres stores rooms in PostgreSQL through the standard database/sql package.
type Postgres struct {
	db *sql.DB
}

// OpenPostgres connects, retrying for up to 30 seconds (the database often
// starts at the same time as the server, for example in docker compose),
// then applies any migrations that have not run yet.
func OpenPostgres(ctx context.Context, url string) (*Postgres, error) {
	db, err := sql.Open("postgres", url)
	if err != nil {
		return nil, err
	}
	// database/sql keeps a pool of connections. These numbers are small on
	// purpose: one server process does not need many, and Postgres has a
	// limit on total connections across all clients.
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	deadline := time.Now().Add(30 * time.Second)
	for {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = db.PingContext(pctx)
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			db.Close()
			return nil, fmt.Errorf("connect to postgres: %w", err)
		}
		time.Sleep(time.Second)
	}

	p := &Postgres{db: db}
	if err := p.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return p, nil
}

// migrate runs every file in migrations/ that has not run before, in name
// order, each inside its own transaction.
func (p *Postgres) migrate(ctx context.Context) error {
	// Several server instances may start together. An advisory lock makes
	// them take turns, so the same migration never runs twice at once.
	// Advisory locks belong to one connection, so we pin one from the pool.
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	const lockID = 727_001 // any constant shared by all instances
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID) //nolint:errcheck

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INT         PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return err
	}

	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		base := strings.TrimPrefix(name, "migrations/")
		version, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: name must start with a number", base)
		}
		var applied bool
		if err := conn.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		body, err := migrationFiles.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", base, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// LoadRoom returns the newest snapshot (or an empty board) and the ops saved after it.
func (p *Postgres) LoadRoom(ctx context.Context, roomID string) (*board.Board, []board.SeqOp, error) {
	b := board.New()
	var data []byte
	err := p.db.QueryRowContext(ctx,
		`SELECT board FROM room_snapshots WHERE room_id = $1 ORDER BY seq DESC LIMIT 1`, roomID).Scan(&data)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No snapshot yet: start from an empty board.
	case err != nil:
		return nil, nil, err
	default:
		if err := json.Unmarshal(data, b); err != nil {
			return nil, nil, fmt.Errorf("decode snapshot: %w", err)
		}
	}

	rows, err := p.db.QueryContext(ctx,
		`SELECT seq, user_name, session, client_seq, op FROM room_ops
		 WHERE room_id = $1 AND seq > $2 ORDER BY seq`, roomID, int64(b.Seq))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var tail []board.SeqOp
	for rows.Next() {
		var (
			so            board.SeqOp
			seq, clientSq int64
			opJSON        []byte
		)
		if err := rows.Scan(&seq, &so.User, &so.From, &clientSq, &opJSON); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(opJSON, &so.Op); err != nil {
			return nil, nil, fmt.Errorf("decode op %d: %w", seq, err)
		}
		so.Seq, so.ClientSeq = uint64(seq), uint64(clientSq)
		tail = append(tail, so)
	}
	return b, tail, rows.Err()
}

// AppendOps inserts ops in one statement and one transaction, if l is still
// the room's lease. ON CONFLICT DO NOTHING makes it idempotent: if a previous attempt actually succeeded but
// we never heard back (a timeout), the retry inserts nothing new.
func (p *Postgres) AppendOps(ctx context.Context, l lease.Lease, ops []board.SeqOp) error {
	if len(ops) == 0 {
		return nil
	}
	roomID := l.Room
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after a successful Commit

	if err := checkLease(ctx, tx, l); err != nil {
		return err
	}
	if err := ensureRoom(ctx, tx, roomID); err != nil {
		return err
	}

	// Build one INSERT with many rows: ($1,$2,...,$6), ($7,...,$12), ...
	// One round trip instead of one per op.
	var sb strings.Builder
	sb.WriteString(`INSERT INTO room_ops (room_id, seq, user_name, session, client_seq, op) VALUES `)
	args := make([]any, 0, len(ops)*6)
	for i, so := range ops {
		opJSON, err := json.Marshal(so.Op)
		if err != nil {
			return err
		}
		if i > 0 {
			sb.WriteString(", ")
		}
		n := i * 6
		fmt.Fprintf(&sb, "($%d, $%d, $%d, $%d, $%d, $%d)", n+1, n+2, n+3, n+4, n+5, n+6)
		args = append(args, roomID, int64(so.Seq), so.User, so.From, int64(so.ClientSeq), opJSON)
	}
	sb.WriteString(` ON CONFLICT (room_id, seq) DO NOTHING`)
	if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveSnapshot stores a board snapshot (if l is still the room's lease),
// deletes all but the newest few, and
// deletes the ops the oldest remaining snapshot already covers (retention).
// All in one transaction, so a crash can never leave ops deleted without the
// snapshot that replaces them.
func (p *Postgres) SaveSnapshot(ctx context.Context, l lease.Lease, seq uint64, boardJSON []byte) error {
	roomID := l.Room
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := checkLease(ctx, tx, l); err != nil {
		return err
	}
	if err := ensureRoom(ctx, tx, roomID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO room_snapshots (room_id, seq, board) VALUES ($1, $2, $3)
		 ON CONFLICT (room_id, seq) DO NOTHING`, roomID, int64(seq), boardJSON); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM room_snapshots WHERE room_id = $1 AND seq NOT IN (
		     SELECT seq FROM room_snapshots WHERE room_id = $1 ORDER BY seq DESC LIMIT $2)`,
		roomID, snapshotsKept); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM room_ops WHERE room_id = $1 AND seq <= (
		     SELECT min(seq) FROM room_snapshots WHERE room_id = $1)`, roomID); err != nil {
		return err
	}
	return tx.Commit()
}

// checkLease is the fencing check. It locks the room's lease row until the
// transaction ends, so a takeover by another instance waits for this write
// to commit, and this write fails if the takeover already happened.
func checkLease(ctx context.Context, tx *sql.Tx, l lease.Lease) error {
	var one int
	err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM room_leases WHERE room_id = $1 AND owner = $2 AND epoch = $3 FOR UPDATE`,
		l.Room, l.Owner, int64(l.Epoch)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return lease.ErrLost
	}
	return err
}

// AcquireLease makes owner the room's owner for ttl, unless another instance
// holds an unexpired lease; then it returns lease.ErrHeld and records owner
// in wanted_by, so the holder can hand the room over.
//
// Expiry is compared with the database's clock (now()), never a server's, so
// instances whose clocks disagree still agree on who owns a room.
func (p *Postgres) AcquireLease(ctx context.Context, roomID, owner string, ttl time.Duration) (lease.Lease, error) {
	var epoch int64
	err := p.db.QueryRowContext(ctx,
		`INSERT INTO room_leases (room_id, owner, epoch, expires_at)
		 VALUES ($1, $2, 1, now() + $3::bigint * interval '1 millisecond')
		 ON CONFLICT (room_id) DO UPDATE
		     SET owner = EXCLUDED.owner, epoch = room_leases.epoch + 1,
		         expires_at = EXCLUDED.expires_at, wanted_by = NULL
		     WHERE room_leases.expires_at < now() OR room_leases.owner = EXCLUDED.owner
		 RETURNING epoch`,
		roomID, owner, ttl.Milliseconds()).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		// Held by someone else: ask them for it.
		if _, err := p.db.ExecContext(ctx,
			`UPDATE room_leases SET wanted_by = $2 WHERE room_id = $1 AND owner <> $2`, roomID, owner); err != nil {
			return lease.Lease{}, err
		}
		return lease.Lease{}, lease.ErrHeld
	}
	if err != nil {
		return lease.Lease{}, err
	}
	return lease.Lease{Room: roomID, Owner: owner, Epoch: uint64(epoch)}, nil
}

// RenewLease extends l by ttl. It returns lease.ErrLost if l is no longer
// current, and handover=true if another instance has asked for the room.
func (p *Postgres) RenewLease(ctx context.Context, l lease.Lease, ttl time.Duration) (handover bool, err error) {
	var wanted sql.NullString
	err = p.db.QueryRowContext(ctx,
		`UPDATE room_leases SET expires_at = now() + $4::bigint * interval '1 millisecond'
		 WHERE room_id = $1 AND owner = $2 AND epoch = $3
		 RETURNING wanted_by`,
		l.Room, l.Owner, int64(l.Epoch), ttl.Milliseconds()).Scan(&wanted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, lease.ErrLost
	}
	return wanted.Valid, err
}

// ReleaseLease expires l now, so another instance can take the room at once.
// The row stays, so the next owner's epoch is still higher.
func (p *Postgres) ReleaseLease(ctx context.Context, l lease.Lease) error {
	_, err := p.db.ExecContext(ctx,
		`UPDATE room_leases SET expires_at = now() WHERE room_id = $1 AND owner = $2 AND epoch = $3`,
		l.Room, l.Owner, int64(l.Epoch))
	return err
}

func ensureRoom(ctx context.Context, tx *sql.Tx, roomID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO rooms (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, roomID)
	return err
}

// Ping checks the database is reachable; used by the /readyz endpoint.
func (p *Postgres) Ping(ctx context.Context) error { return p.db.PingContext(ctx) }

// Close closes every pooled connection.
func (p *Postgres) Close() error { return p.db.Close() }
