package realtime

import (
	"context"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/lease"
)

// Store is what a room needs from storage. It is defined here, where it is
// used, rather than in the store package. This is "dependency inversion":
// realtime does not import store at all. Any type with these methods works,
// which is why tests can use store.Memory and production can use
// store.Postgres without this package changing.
type Store interface {
	// LoadRoom returns the newest snapshot (or an empty board) and every op
	// saved after it, in order.
	LoadRoom(ctx context.Context, roomID string) (*board.Board, []board.SeqOp, error)
	// AppendOps saves ops if l is still the room's lease (else lease.ErrLost).
	// Saving an op twice must be harmless.
	AppendOps(ctx context.Context, l lease.Lease, ops []board.SeqOp) error
	// SaveSnapshot saves the full board as of seq, if l is still the room's lease.
	SaveSnapshot(ctx context.Context, l lease.Lease, seq uint64, boardJSON []byte) error

	// AcquireLease makes owner the room's owner for ttl, or returns
	// lease.ErrHeld (and asks the current holder to hand the room over).
	AcquireLease(ctx context.Context, roomID, owner string, ttl time.Duration) (lease.Lease, error)
	// RenewLease extends l. handover reports that another instance asked for the room.
	RenewLease(ctx context.Context, l lease.Lease, ttl time.Duration) (handover bool, err error)
	// ReleaseLease lets another instance take the room right away.
	ReleaseLease(ctx context.Context, l lease.Lease) error
}
