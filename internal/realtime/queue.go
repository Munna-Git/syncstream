package realtime

import (
	"sync"
	"sync/atomic"
)

// sendQueue holds the messages waiting to be written to one client. It is
// where backpressure is handled. It has two lanes:
//
//   - reliable: a bounded FIFO channel for messages that must all arrive in
//     order (board ops, joins and leaves). If it is full, the client cannot
//     keep up, and the room disconnects it. Dropping one op instead would
//     leave that client with a wrong board forever.
//
//   - ephemeral: a single slot holding only the newest presence message.
//     Writing a new one replaces the old one ("coalescing"). Only the latest
//     cursor positions matter, so a slow client simply skips stale frames
//     and this lane can never grow.
//
// The room goroutine is the only writer; the client's writePump is the only reader.
type sendQueue struct {
	reliable  chan []byte
	ephemeral atomic.Pointer[[]byte]
	wake      chan struct{} // capacity 1: "the ephemeral slot has something"

	done      chan struct{} // closed when the client should be disconnected
	closeOnce sync.Once
	// Written once, before done is closed. Closing a channel "happens before"
	// a receive that sees it closed, so readers after <-done see these values
	// without any extra locking.
	closeCode   int
	closeReason string
	drain       bool // deliver what is already queued before closing
}

func newSendQueue(size int) *sendQueue {
	return &sendQueue{
		reliable: make(chan []byte, size),
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
}

// push adds a reliable message without ever blocking. It returns false if the
// queue is full, which means the client is too slow.
func (q *sendQueue) push(msg []byte) bool {
	select {
	case q.reliable <- msg:
		return true
	default:
		return false
	}
}

// setEphemeral replaces the presence message waiting to be sent. It reports
// whether an unsent older one was replaced.
func (q *sendQueue) setEphemeral(msg []byte) (replaced bool) {
	old := q.ephemeral.Swap(&msg)
	select {
	case q.wake <- struct{}{}:
	default: // writePump has already been woken and will see the new value
	}
	return old != nil
}

// takeEphemeral removes and returns the waiting presence message, if any.
func (q *sendQueue) takeEphemeral() []byte {
	if p := q.ephemeral.Swap(nil); p != nil {
		return *p
	}
	return nil
}

// close asks writePump to send a close frame and stop. Only the first call
// has any effect. The reliable channel itself is never closed, so a late push
// can never panic; it just sits there until the queue is garbage collected.
func (q *sendQueue) close(code int, reason string, drain bool) {
	q.closeOnce.Do(func() {
		q.closeCode, q.closeReason, q.drain = code, reason, drain
		close(q.done)
	})
}

func (q *sendQueue) closed() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}
