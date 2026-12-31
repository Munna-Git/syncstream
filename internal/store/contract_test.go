package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/lease"
)

// storage is what both implementations provide.
type storage interface {
	LoadRoom(ctx context.Context, roomID string) (*board.Board, []board.SeqOp, error)
	AppendOps(ctx context.Context, l lease.Lease, ops []board.SeqOp) error
	SaveSnapshot(ctx context.Context, l lease.Lease, seq uint64, boardJSON []byte) error
	AcquireLease(ctx context.Context, roomID, owner string, ttl time.Duration) (lease.Lease, error)
	RenewLease(ctx context.Context, l lease.Lease, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, l lease.Lease) error
}

// runContract checks the behaviour every store must have. memory_test.go and
// postgres_test.go both call it, so the two can never quietly disagree.
// countOps reports how many ops a store holds for a room, which the
// interface itself does not expose.
func runContract(t *testing.T, s storage, roomPrefix string, countOps func(roomID string) int) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// own returns a lease on room for the tests below, acquiring it once.
	held := map[string]lease.Lease{}
	own := func(t *testing.T, room string) lease.Lease {
		t.Helper()
		if l, ok := held[room]; ok {
			return l
		}
		l, err := s.AcquireLease(ctx, room, "contract", time.Minute)
		if err != nil {
			t.Fatalf("acquire lease on %s: %v", room, err)
		}
		held[room] = l
		return l
	}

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
		if err := s.AppendOps(ctx, own(t, room), makeOps(4, 6)); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendOps(ctx, own(t, room), makeOps(1, 3)); err != nil {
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
			if err := s.AppendOps(ctx, own(t, room), ops); err != nil {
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
		if err := s.AppendOps(ctx, own(t, room), ops); err != nil {
			t.Fatal(err)
		}
		// Snapshot after op 3.
		b := board.New()
		if _, err := b.ApplyAll(ops[:3]); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(b)
		if err := s.SaveSnapshot(ctx, own(t, room), 3, data); err != nil {
			t.Fatal(err)
		}
		// An older snapshot arriving late must not win.
		old := board.New()
		_, _ = old.ApplyAll(ops[:1])
		oldData, _ := json.Marshal(old)
		if err := s.SaveSnapshot(ctx, own(t, room), 1, oldData); err != nil {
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
		if err := s.AppendOps(ctx, own(t, roomPrefix+"left"), makeOps(1, 2)); err != nil {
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
		if err := s.AppendOps(ctx, own(t, room), ops); err != nil {
			t.Fatal(err)
		}
		b := board.New()
		for _, so := range ops {
			if err := b.Apply(so.Seq, so.Op); err != nil {
				t.Fatal(err)
			}
			if so.Seq%2 == 0 && so.Seq <= 8 { // snapshots at 2, 4, 6, 8
				data, _ := json.Marshal(b)
				if err := s.SaveSnapshot(ctx, own(t, room), so.Seq, data); err != nil {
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

	t.Run("leases: one owner at a time, and writes are fenced", func(t *testing.T) {
		room := roomPrefix + "lease"
		ttl := 300 * time.Millisecond
		a, err := s.AcquireLease(ctx, room, "inst-a", ttl)
		if err != nil || a.Epoch == 0 {
			t.Fatalf("first acquire: lease %+v, err %v", a, err)
		}
		if _, err := s.AcquireLease(ctx, room, "inst-b", ttl); !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("second instance acquiring a held room: err = %v, want ErrHeld", err)
		}
		// The holder learns that someone else asked for the room.
		if handover, err := s.RenewLease(ctx, a, ttl); err != nil || !handover {
			t.Fatalf("renew: handover=%v err=%v, want handover=true", handover, err)
		}
		if err := s.AppendOps(ctx, a, makeOps(1, 1)); err != nil {
			t.Fatal(err)
		}

		// A stops renewing (it crashed, or lost its network). Once the lease
		// expires, B takes the room with a higher epoch...
		time.Sleep(ttl + 200*time.Millisecond)
		b, err := s.AcquireLease(ctx, room, "inst-b", ttl)
		if err != nil || b.Epoch <= a.Epoch {
			t.Fatalf("takeover: lease %+v, err %v; want an epoch above %d", b, err, a.Epoch)
		}
		// ...and A, if it is still running, can no longer write.
		if err := s.AppendOps(ctx, a, makeOps(2, 2)); !errors.Is(err, lease.ErrLost) {
			t.Fatalf("old owner AppendOps: err = %v, want ErrLost", err)
		}
		if err := s.SaveSnapshot(ctx, a, 1, []byte(`{"seq":1,"notes":{}}`)); !errors.Is(err, lease.ErrLost) {
			t.Fatalf("old owner SaveSnapshot: err = %v, want ErrLost", err)
		}
		if _, err := s.RenewLease(ctx, a, ttl); !errors.Is(err, lease.ErrLost) {
			t.Fatalf("old owner RenewLease: err = %v, want ErrLost", err)
		}
		if err := s.AppendOps(ctx, b, makeOps(2, 2)); err != nil {
			t.Fatalf("new owner AppendOps: %v", err)
		}
		if handover, err := s.RenewLease(ctx, b, ttl); err != nil || handover {
			t.Fatalf("new owner renew: handover=%v err=%v, want false and nil", handover, err)
		}
	})

	t.Run("a released lease can be taken at once", func(t *testing.T) {
		room := roomPrefix + "release"
		a, err := s.AcquireLease(ctx, room, "inst-a", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ReleaseLease(ctx, a); err != nil {
			t.Fatal(err)
		}
		b, err := s.AcquireLease(ctx, room, "inst-b", time.Minute)
		if err != nil || b.Epoch <= a.Epoch {
			t.Fatalf("acquire after release: lease %+v, err %v", b, err)
		}
		// A late release from the old owner must not free B's lease.
		if err := s.ReleaseLease(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AcquireLease(ctx, room, "inst-c", time.Minute); !errors.Is(err, lease.ErrHeld) {
			t.Fatalf("stale release freed the room: err = %v, want ErrHeld", err)
		}
	})
}
