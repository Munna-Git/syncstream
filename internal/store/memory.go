// Package store saves and loads room state.
//
// A room is stored as two things:
//   - snapshots: the full board at some sequence number S
//   - an op log: every accepted op, keyed by (room, seq)
//
// To load a room, take the newest snapshot and replay the ops after it.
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

	"github.com/Munna-Git/syncstream/internal/board"
)

// Memory keeps everything in maps. Data is lost when the process exits.
type Memory struct {
	mu    sync.Mutex
	rooms map[string]*memRoom
}

// snapshotsKept is how many snapshots per room both stores keep. Ops at or
// below the oldest kept snapshot are deleted: no load can ever need them,
// because loading always starts from the newest snapshot.
const snapshotsKept = 3

type memRoom struct {
	snapshots []memSnapshot // ascending by seq, at most snapshotsKept
	ops       map[uint64]board.SeqOp
}

type memSnapshot struct {
	seq  uint64
	data []byte // board JSON
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory {
	return &Memory{rooms: make(map[string]*memRoom)}
}

func (m *Memory) room(id string) *memRoom {
	r, ok := m.rooms[id]
	if !ok {
		r = &memRoom{ops: make(map[uint64]board.SeqOp)}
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

// AppendOps saves ops. Saving an op whose seq already exists does nothing,
// so a retry after a timeout can never create duplicates.
func (m *Memory) AppendOps(ctx context.Context, roomID string, ops []board.SeqOp) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(roomID)
	for _, op := range ops {
		if _, exists := r.ops[op.Seq]; !exists {
			r.ops[op.Seq] = op
		}
	}
	return nil
}

// SaveSnapshot stores the board JSON taken at seq, keeps the newest
// snapshotsKept snapshots, and deletes ops that the oldest kept one covers.
// A late, older snapshot never becomes the one that loads.
func (m *Memory) SaveSnapshot(ctx context.Context, roomID string, seq uint64, boardJSON []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(roomID)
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

// Ping always succeeds; it exists so Memory and Postgres look the same to the server.
func (m *Memory) Ping(ctx context.Context) error { return ctx.Err() }

// Close does nothing for the in-memory store.
func (m *Memory) Close() error { return nil }
