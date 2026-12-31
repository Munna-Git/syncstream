package realtime

import "github.com/Munna-Git/syncstream/internal/board"

// history keeps the most recent ops in a fixed-size ring buffer, so a client
// that briefly lost its connection can be sent just the ops it missed
// instead of the whole board.
//
// Ops are added in sequence order with no gaps, so the op with sequence
// number s sits at a position we can compute instead of searching for.
//
// The buffer grows as ops arrive and only becomes a ring once it reaches
// size, so a quiet room does not reserve space for 1,000 ops it never has.
type history struct {
	buf   []board.SeqOp
	size  int // capacity once full
	start int // index of the oldest op
	n     int // how many slots are filled
}

func newHistory(size int) *history {
	return &history{size: size}
}

// add appends op, overwriting the oldest one when full.
func (h *history) add(op board.SeqOp) {
	if len(h.buf) < h.size {
		h.buf = append(h.buf, op) // still growing: start stays 0
		h.n++
		return
	}
	h.buf[h.start] = op
	h.start = (h.start + 1) % len(h.buf)
}

// since returns every op with Seq > after, given that current is the room's
// latest seq. ok is false when the history no longer reaches back that far
// (or the client claims to be ahead of the server), and the caller must send
// the full board instead.
func (h *history) since(after, current uint64) (ops []board.SeqOp, ok bool) {
	if after == current {
		return nil, true
	}
	if after > current || h.n == 0 {
		return nil, false
	}
	oldest := h.buf[h.start].Seq
	if after+1 < oldest {
		return nil, false
	}
	skip := int(after + 1 - oldest)
	ops = make([]board.SeqOp, 0, h.n-skip)
	for i := skip; i < h.n; i++ {
		ops = append(ops, h.buf[(h.start+i)%len(h.buf)])
	}
	return ops, true
}
