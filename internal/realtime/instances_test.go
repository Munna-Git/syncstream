package realtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/lease"
	"github.com/Munna-Git/syncstream/internal/protocol"
	"github.com/Munna-Git/syncstream/internal/store"
)

// These tests run two hubs against one store: two server instances sharing
// one database. The lease TTL is short so expiry happens within the test.

const testLeaseTTL = 300 * time.Millisecond

func newInstance(t *testing.T, name string, st Store) *Hub {
	t.Helper()
	cfg := testConfig()
	cfg.InstanceID = name
	cfg.LeaseTTL = testLeaseTTL
	return newTestHub(t, cfg, st)
}

func TestOnlyOneInstanceRunsARoom(t *testing.T) {
	st := store.NewMemory()
	a, b := newInstance(t, "inst-a", st), newInstance(t, "inst-b", st)

	asha := newTestClient(a, "asha", "r1", "sess-aaaa")
	mustJoin(t, a, asha, 0)
	recv(t, asha)

	_, err := b.Join(context.Background(), "r1", newTestClient(b, "ben", "r1", "sess-bbbb"), 0)
	if !errors.Is(err, ErrRoomElsewhere) {
		t.Fatalf("second instance joined a room the first one runs: err = %v", err)
	}
}

// When another instance asks for a room (because the proxy now routes the
// room to it), the owner saves, hands over, and its clients reconnect there.
func TestRoomIsHandedOverToTheInstanceThatAsks(t *testing.T) {
	st := store.NewMemory()
	a, b := newInstance(t, "inst-a", st), newInstance(t, "inst-b", st)

	asha := newTestClient(a, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, a, asha, 0)
	recv(t, asha)
	sendOp(r, asha, 1, createNote("n1"))
	recvType(t, asha, protocol.TypeOp)

	// Ben lands on instance B, which is refused but asks A for the room.
	if _, err := b.Join(context.Background(), "r1", newTestClient(b, "ben", "r1", "sess-bbbb"), 0); !errors.Is(err, ErrRoomElsewhere) {
		t.Fatalf("err = %v, want ErrRoomElsewhere", err)
	}

	// Within one renewal interval, A hands over: Asha is told to reconnect.
	if m := recvType(t, asha, protocol.TypeReconnect); m.AfterMs < 500 {
		t.Fatalf("reconnect = %+v", m)
	}
	if code := waitClosed(t, asha); code != protocol.CloseServerRestart {
		t.Fatalf("closed with %d, want %d", code, protocol.CloseServerRestart)
	}

	// Ben retries (as the browser does) and now gets the room, with Asha's note.
	var ben *Client
	eventually(t, "instance B to take the room", func() bool {
		ben = newTestClient(b, "ben", "r1", "sess-bbbb")
		_, err := b.Join(context.Background(), "r1", ben, 0)
		return err == nil
	})
	if m := recv(t, ben); m.Type != protocol.TypeWelcome || m.Board.Notes["n1"] == nil {
		t.Fatalf("B's room is missing A's note: %+v", m)
	}
}

// partitionedStore behaves like a store this instance can no longer renew
// its leases with (as in a network problem), while writes still reach it.
type partitionedStore struct {
	Store
	cutOff atomic.Bool
}

func (p *partitionedStore) RenewLease(ctx context.Context, l lease.Lease, ttl time.Duration) (bool, error) {
	if p.cutOff.Load() {
		return false, errors.New("network unreachable")
	}
	return p.Store.RenewLease(ctx, l, ttl)
}

// Split-brain protection: if A's lease expires and B takes the room, A's
// writes are refused (fencing) and A closes the room instead of carrying on.
func TestFencingStopsAnInstanceThatLostItsLease(t *testing.T) {
	shared := store.NewMemory()
	aStore := &partitionedStore{Store: shared}
	a, b := newInstance(t, "inst-a", aStore), newInstance(t, "inst-b", shared)

	asha := newTestClient(a, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, a, asha, 0)
	recv(t, asha)
	sendOp(r, asha, 1, createNote("n1"))
	recvType(t, asha, protocol.TypeOp)
	eventually(t, "op 1 to be saved", func() bool {
		_, tail, _ := shared.LoadRoom(context.Background(), "r1")
		return len(tail) == 1
	})

	aStore.cutOff.Store(true) // A can no longer renew; its lease runs out

	var ben *Client
	eventually(t, "instance B to take over after A's lease expires", func() bool {
		ben = newTestClient(b, "ben", "r1", "sess-bbbb")
		_, err := b.Join(context.Background(), "r1", ben, 0)
		return err == nil
	})
	recv(t, ben)

	// A does not know yet. Its next write is refused, so it closes the room.
	sendOp(r, asha, 2, createNote("n2"))
	if code := waitClosed(t, asha); code != protocol.CloseServerRestart {
		t.Fatalf("A's client closed with %d, want %d", code, protocol.CloseServerRestart)
	}
	b2, tail, _ := shared.LoadRoom(context.Background(), "r1")
	b2.ApplyAll(tail)
	if b2.Notes["n2"] != nil {
		t.Fatal("a write from the instance that lost the lease reached storage")
	}
}
