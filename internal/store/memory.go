// Package store saves and loads room state.
//
// A room is stored as two things:
//   - snapshots: the full board at some sequence number S
//   - an op log: every accepted op, keyed by (room, seq)
//
// To load a room, take the newest snapshot and replay the ops after it.
//
// Writes are fenced by a room lease (see package lease): a write only
// succeeds if the caller's lease is still the current one for that room.
//
// Two implementations share one contract (see contract_test.go):
//   - Memory: for tests and for running locally without Postgres
//   - Postgres: for real deployments
package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/lease"
)

// Memory keeps everything in maps. Data is lost when the process exits.
type Memory struct {
	mu    sync.Mutex
	rooms map[string]*memRoom

	// Accounts (memory_accounts.go).
	users      map[int64]*memUser
	userByName map[string]int64 // lower-case username -> id
	nextUserID int64
	sessions   map[string]memSession // by token hash
}

// snapshotsKept is how many snapshots per room both stores keep. Ops at or
// below the oldest kept snapshot are deleted: no load can ever need them,
// because loading always starts from the newest snapshot.
const snapshotsKept = 3

type memRoom struct {
	snapshots []memSnapshot // ascending by seq, at most snapshotsKept
	ops       map[uint64]board.SeqOp

	// The room's lease. Epoch only ever increases, even across releases.
	leaseOwner   string
	leaseEpoch   uint64
	leaseExpires time.Time
	wantedBy     string // an instance that asked for the room while it was held

	// Ownership and permissions (memory_accounts.go).
	ownerID int64
	private bool
	members map[int64]string // user id -> role
}

// holds reports whether l is the room's current lease.
func (r *memRoom) holds(l lease.Lease) bool {
	return r.leaseOwner == l.Owner && r.leaseEpoch == l.Epoch
}

type memSnapshot struct {
	seq  uint64
	data []byte // board JSON
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{
		rooms:      make(map[string]*memRoom),
		users:      make(map[int64]*memUser),
		userByName: make(map[string]int64),
		sessions:   make(map[string]memSession),
	}
}

func (m *Memory) room(id string) *memRoom {
	r, ok := m.rooms[id]
	if !ok {
		r = &memRoom{ops: make(map[uint64]board.SeqOp), members: make(map[int64]string)}
		m.rooms[id] = r
	}
	return r
}

// LoadRoom returns the newest snapshot (or an empty board) and every op
// saved after it, in sequence order.
func (m *Memory) LoadRoom(ctx context.Context, roomID string) (*board.Board, []board.SeqOp, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	r := m.room(roomID)
	b := board.New()
	if n := len(r.snapshots); n > 0 {
		if err := json.Unmarshal(r.snapshots[n-1].data, b); err != nil {
			return nil, nil, fmt.Errorf("decode snapshot: %w", err)
		}
	}
	var tail []board.SeqOp
	for seq, op := range r.ops {
		if seq > b.Seq {
			tail = append(tail, op)
		}
	}
	sort.Slice(tail, func(i, j int) bool { return tail[i].Seq < tail[j].Seq })
	return b, tail, nil
}

// AppendOps saves ops if l is still the room's lease. Saving an op whose seq
// already exists does nothing, so a retry after a timeout can never create
// duplicates.
func (m *Memory) AppendOps(ctx context.Context, l lease.Lease, ops []board.SeqOp) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(l.Room)
	if !r.holds(l) {
		return lease.ErrLost
	}
	for _, op := range ops {
		if _, exists := r.ops[op.Seq]; !exists {
			r.ops[op.Seq] = op
		}
	}
	return nil
}

// SaveSnapshot stores the board JSON taken at seq if l is still the room's
// lease, keeps the newest snapshotsKept snapshots, and deletes ops that the
// oldest kept one covers. A late, older snapshot never becomes the one that loads.
func (m *Memory) SaveSnapshot(ctx context.Context, l lease.Lease, seq uint64, boardJSON []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(l.Room)
	if !r.holds(l) {
		return lease.ErrLost
	}
	for _, s := range r.snapshots {
		if s.seq == seq {
			return nil // already saved (a retry)
		}
	}
	// Copy the data: the caller may reuse its slice.
	r.snapshots = append(r.snapshots, memSnapshot{seq: seq, data: append([]byte(nil), boardJSON...)})
	sort.Slice(r.snapshots, func(i, j int) bool { return r.snapshots[i].seq < r.snapshots[j].seq })
	if len(r.snapshots) > snapshotsKept {
		r.snapshots = r.snapshots[len(r.snapshots)-snapshotsKept:]
	}
	oldest := r.snapshots[0].seq
	for s := range r.ops {
		if s <= oldest {
			delete(r.ops, s)
		}
	}
	return nil
}

// AcquireLease makes owner the room's owner for ttl, if nobody else holds an
// unexpired lease. Otherwise it returns lease.ErrHeld and records that owner
// wants the room, so the current holder can hand it over.
func (m *Memory) AcquireLease(ctx context.Context, roomID, owner string, ttl time.Duration) (lease.Lease, error) {
	if err := ctx.Err(); err != nil {
		return lease.Lease{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(roomID)
	now := time.Now()
	if r.leaseOwner != "" && r.leaseOwner != owner && now.Before(r.leaseExpires) {
		r.wantedBy = owner
		return lease.Lease{}, lease.ErrHeld
	}
	r.leaseOwner, r.leaseExpires, r.wantedBy = owner, now.Add(ttl), ""
	r.leaseEpoch++
	return lease.Lease{Room: roomID, Owner: owner, Epoch: r.leaseEpoch}, nil
}

// RenewLease extends l by ttl. It returns lease.ErrLost if l is no longer
// current, and handover=true if another instance has asked for the room.
func (m *Memory) RenewLease(ctx context.Context, l lease.Lease, ttl time.Duration) (handover bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(l.Room)
	if !r.holds(l) {
		return false, lease.ErrLost
	}
	r.leaseExpires = time.Now().Add(ttl)
	return r.wantedBy != "", nil
}

// ReleaseLease expires l now, so another instance can take the room at once.
// The epoch is kept, so the next owner still gets a higher one.
func (m *Memory) ReleaseLease(ctx context.Context, l lease.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.room(l.Room); r.holds(l) {
		r.leaseExpires = time.Now()
	}
	return nil
}

// Ping always succeeds; it exists so Memory and Postgres look the same to the server.
func (m *Memory) Ping(ctx context.Context) error { return ctx.Err() }

// Close does nothing for the in-memory store.
func (m *Memory) Close() error { return nil }
