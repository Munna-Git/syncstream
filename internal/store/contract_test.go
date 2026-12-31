package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
)

// storage is what both implementations provide.
type storage interface {
	LoadRoom(ctx context.Context, roomID string) (*board.Board, []board.SeqOp, error)
	AppendOps(ctx context.Context, roomID string, ops []board.SeqOp) error
	SaveSnapshot(ctx context.Context, roomID string, seq uint64, boardJSON []byte) error
}

// runContract checks the behaviour every store must have. memory_test.go and
// postgres_test.go both call it, so the two can never quietly disagree.
// countOps reports how many ops a store holds for a room, which the
// interface itself does not expose.
func runContract(t *testing.T, s storage, roomPrefix string, countOps func(roomID string) int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// makeOps returns valid ops from..to that create notes n<from>..n<to>.
	makeOps := func(from, to uint64) []board.SeqOp {
		var ops []board.SeqOp
		for seq := from; seq <= to; seq++ {
			ops = append(ops, board.SeqOp{
				Seq: seq, User: "asha", From: "session-1", ClientSeq: seq,
				Op: board.Op{Kind: board.KindCreate, ID: fmt.Sprintf("n%d", seq), X: 1, Y: 2, Color: "pink"},
			})
		}
		return ops
	}

	t.Run("new room is empty", func(t *testing.T) {
		b, tail, err := s.LoadRoom(ctx, roomPrefix+"empty")
		if err != nil {
			t.Fatal(err)
		}
		if b.Seq != 0 || len(b.Notes) != 0 || len(tail) != 0 {
			t.Fatalf("got seq=%d notes=%d tail=%d, want all zero", b.Seq, len(b.Notes), len(tail))
		}
	})

	t.Run("ops come back in order", func(t *testing.T) {
		room := roomPrefix + "ordered"
		if err := s.AppendOps(ctx, room, makeOps(4, 6)); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendOps(ctx, room, makeOps(1, 3)); err != nil {
			t.Fatal(err)
		}
		_, tail, err := s.LoadRoom(ctx, room)
		if err != nil {
			t.Fatal(err)
		}
		if len(tail) != 6 {
			t.Fatalf("got %d ops, want 6", len(tail))
		}
		for i, op := range tail {
			if op.Seq != uint64(i+1) || op.User != "asha" || op.From != "session-1" || op.Op.ID != fmt.Sprintf("n%d", i+1) {
				t.Fatalf("op %d = %+v", i, op)
			}
		}
	})

	t.Run("appending the same seq twice is harmless", func(t *testing.T) {
		room := roomPrefix + "idempotent"
		ops := makeOps(1, 3)
		for range 2 {
			if err := s.AppendOps(ctx, room, ops); err != nil {
				t.Fatal(err)
			}
		}
		_, tail, err := s.LoadRoom(ctx, room)
		if err != nil {
			t.Fatal(err)
		}
		if len(tail) != 3 {
			t.Fatalf("got %d ops, want 3", len(tail))
		}
	})

	t.Run("snapshot plus tail", func(t *testing.T) {
		room := roomPrefix + "snapshot"
		ops := makeOps(1, 5)
		if err := s.AppendOps(ctx, room, ops); err != nil {
			t.Fatal(err)
		}
		// Snapshot after op 3.
		b := board.New()
		if _, err := b.ApplyAll(ops[:3]); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(b)
		if err := s.SaveSnapshot(ctx, room, 3, data); err != nil {
			t.Fatal(err)
		}
		// An older snapshot arriving late must not win.
		old := board.New()
		_, _ = old.ApplyAll(ops[:1])
		oldData, _ := json.Marshal(old)
		if err := s.SaveSnapshot(ctx, room, 1, oldData); err != nil {
			t.Fatal(err)
		}

		loaded, tail, err := s.LoadRoom(ctx, room)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Seq != 3 || len(loaded.Notes) != 3 {
			t.Fatalf("snapshot seq=%d notes=%d, want 3 and 3", loaded.Seq, len(loaded.Notes))
		}
		if len(tail) != 2 || tail[0].Seq != 4 || tail[1].Seq != 5 {
			t.Fatalf("tail = %+v, want seqs 4 and 5", tail)
		}
		if _, err := loaded.ApplyAll(tail); err != nil {
			t.Fatal(err)
		}
		if loaded.Seq != 5 || len(loaded.Notes) != 5 {
			t.Fatalf("after replay seq=%d notes=%d, want 5 and 5", loaded.Seq, len(loaded.Notes))
		}
	})

	t.Run("rooms are separate", func(t *testing.T) {
		if err := s.AppendOps(ctx, roomPrefix+"left", makeOps(1, 2)); err != nil {
			t.Fatal(err)
		}
		_, tail, err := s.LoadRoom(ctx, roomPrefix+"right")
		if err != nil {
			t.Fatal(err)
		}
		if len(tail) != 0 {
			t.Fatalf("room right sees %d ops from room left", len(tail))
		}
	})

	t.Run("ops covered by old snapshots are deleted", func(t *testing.T) {
		room := roomPrefix + "retention"
		ops := makeOps(1, 10)
		if err := s.AppendOps(ctx, room, ops); err != nil {
			t.Fatal(err)
		}
		b := board.New()
		for _, so := range ops {
			if err := b.Apply(so.Seq, so.Op); err != nil {
				t.Fatal(err)
			}
			if so.Seq%2 == 0 && so.Seq <= 8 { // snapshots at 2, 4, 6, 8
				data, _ := json.Marshal(b)
				if err := s.SaveSnapshot(ctx, room, so.Seq, data); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Snapshots 4, 6 and 8 are kept, so ops 1-4 can never be needed again.
		if n := countOps(room); n != 6 {
			t.Fatalf("store holds %d ops, want 6 (ops 5-10)", n)
		}
		loaded, tail, err := s.LoadRoom(ctx, room)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loaded.ApplyAll(tail); err != nil || loaded.Seq != 10 {
			t.Fatalf("after retention the room loads to seq %d (err %v), want 10", loaded.Seq, err)
		}
	})
}
