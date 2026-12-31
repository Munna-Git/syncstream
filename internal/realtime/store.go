package realtime

import (
	"context"

	"github.com/Munna-Git/syncstream/internal/board"
)

// Store is what a room needs from storage. It is defined here, where it is
// used, rather than in the store package. This is "dependency inversion":
// realtime does not import store at all. Any type with these three methods
// works, which is why tests can use store.Memory and production can use
// store.Postgres without this package changing.
type Store interface {
	// LoadRoom returns the newest snapshot (or an empty board) and every op
	// saved after it, in order.
	LoadRoom(ctx context.Context, roomID string) (*board.Board, []board.SeqOp, error)
	// AppendOps saves ops. Saving an op twice must be harmless.
	AppendOps(ctx context.Context, roomID string, ops []board.SeqOp) error
	// SaveSnapshot saves the full board as of seq.
	SaveSnapshot(ctx context.Context, roomID string, seq uint64, boardJSON []byte) error
}
