package realtime

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/protocol"
	"github.com/Munna-Git/syncstream/internal/store"
)

// These helpers drive rooms directly, without sockets: a test client is a
// Client with no connection, and the test reads its send queue the way
// writePump would. That keeps room tests fast and exact.

const waitTime = 2 * time.Second

func testConfig() Config {
	return Config{
		SendBuffer:       64,
		PresenceInterval: 10 * time.Millisecond,
		FlushInterval:    20 * time.Millisecond,
		SnapshotInterval: time.Hour,
		IdleTimeout:      time.Hour,
		FlushTimeout:     2 * time.Second,
	}.withDefaults()
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestHub(t *testing.T, cfg Config, st Store) *Hub {
	t.Helper()
	if st == nil {
		st = store.NewMemory()
	}
	h := NewHub(cfg, st, quietLogger())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.Shutdown(ctx)
	})
	return h
}

func newTestClient(h *Hub, user, roomID, session string) *Client {
	c := NewClient(nil, user, roomID, auth.RoleEditor, h.cfg, h.log)
	c.session = session
	return c
}

func mustJoin(t *testing.T, h *Hub, c *Client, lastSeq uint64) *Room {
	t.Helper()
	r, err := h.Join(context.Background(), c.roomID, c, lastSeq)
	if err != nil {
		t.Fatalf("join %s: %v", c.session, err)
	}
	return r
}

// recv returns the next reliable message queued for c.
func recv(t *testing.T, c *Client) protocol.ServerMessage {
	t.Helper()
	select {
	case data := <-c.q.reliable:
		var m protocol.ServerMessage
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		return m
	case <-time.After(waitTime):
		t.Fatalf("%s: no message within %v", c.session, waitTime)
		return protocol.ServerMessage{}
	}
}

// recvType skips messages until one of type typ arrives.
func recvType(t *testing.T, c *Client, typ string) protocol.ServerMessage {
	t.Helper()
	for range 100 {
		if m := recv(t, c); m.Type == typ {
			return m
		}
	}
	t.Fatalf("%s: no %q message", c.session, typ)
	return protocol.ServerMessage{}
}

func expectNothing(t *testing.T, c *Client, d time.Duration) {
	t.Helper()
	select {
	case data := <-c.q.reliable:
		t.Fatalf("%s: unexpected message %s", c.session, data)
	case <-time.After(d):
	}
}

// waitClosed waits until the room closes c's queue and returns the close code.
func waitClosed(t *testing.T, c *Client) int {
	t.Helper()
	select {
	case <-c.q.done:
		return c.q.closeCode
	case <-time.After(waitTime):
		t.Fatalf("%s was not disconnected", c.session)
		return 0
	}
}

func sendOp(r *Room, c *Client, clientSeq uint64, op board.Op) {
	r.submit(c, protocol.Inbound{Type: protocol.TypeOp, ClientSeq: clientSeq, Op: &op})
}

func createNote(id string) board.Op {
	return board.Op{Kind: board.KindCreate, ID: id, X: 1, Y: 2, Text: "hello", Color: "yellow"}
}

func moveNote(id string, x, y float64) board.Op {
	return board.Op{Kind: board.KindMove, ID: id, X: x, Y: y}
}

// eventually polls cond until it is true or the wait time runs out.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTime)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}
