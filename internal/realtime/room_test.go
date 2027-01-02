package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/metrics"
	"github.com/Munna-Git/syncstream/internal/protocol"
	"github.com/Munna-Git/syncstream/internal/store"
)

func TestJoinGetsWelcome(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	mustJoin(t, h, a, 0)

	m := recv(t, a)
	if m.Type != protocol.TypeWelcome || m.Seq != 0 || m.You.Session != "sess-aaaa" {
		t.Fatalf("got %+v, want a welcome at seq 0", m)
	}
	if len(m.Members) != 1 || m.Members[0].User != "asha" {
		t.Fatalf("members = %+v", m.Members)
	}
}

func TestOpsReachOnlyTheirRoom(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	b := newTestClient(h, "ben", "r1", "sess-bbbb")
	c := newTestClient(h, "chen", "r2", "sess-cccc")
	r1 := mustJoin(t, h, a, 0)
	mustJoin(t, h, b, 0)
	mustJoin(t, h, c, 0)
	recvType(t, a, protocol.TypeUserJoined) // a learns that b joined
	recv(t, b)                              // b's welcome
	recv(t, c)                              // c's welcome

	sendOp(r1, a, 1, createNote("n1"))

	for _, cl := range []*Client{a, b} {
		m := recvType(t, cl, protocol.TypeOp)
		if m.Seq != 1 || m.From != "sess-aaaa" || m.ClientSeq != 1 || m.Op.ID != "n1" {
			t.Fatalf("%s got %+v", cl.session, m)
		}
	}
	expectNothing(t, c, 50*time.Millisecond)
}

func TestSequencingAndRejection(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, h, a, 0)
	recv(t, a)

	sendOp(r, a, 1, createNote("n1"))
	sendOp(r, a, 2, moveNote("missing", 5, 5)) // rejected
	sendOp(r, a, 3, moveNote("n1", 5, 5))

	if m := recv(t, a); m.Type != protocol.TypeOp || m.Seq != 1 {
		t.Fatalf("want op seq 1, got %+v", m)
	}
	if m := recv(t, a); m.Type != protocol.TypeOpRejected || m.ClientSeq != 2 || m.Reason != "not_found" {
		t.Fatalf("want op_rejected for client_seq 2, got %+v", m)
	}
	// The rejected op did not use up a sequence number.
	if m := recv(t, a); m.Type != protocol.TypeOp || m.Seq != 2 || m.ClientSeq != 3 {
		t.Fatalf("want op seq 2 (client_seq 3), got %+v", m)
	}
}

func TestReconnectGetsReplayAndReplacesGhost(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	b := newTestClient(h, "ben", "r1", "sess-bbbb")
	r := mustJoin(t, h, a, 0)
	mustJoin(t, h, b, 0)
	recv(t, a)
	recv(t, a) // user_joined
	recv(t, b)
	for i := uint64(1); i <= 5; i++ {
		sendOp(r, b, i, createNote(fmt.Sprintf("n%d", i)))
	}
	for range 5 {
		recvType(t, b, protocol.TypeOp)
	}

	// Asha's page reconnects with the same session, having seen up to seq 2.
	a2 := newTestClient(h, "asha", "r1", "sess-aaaa")
	mustJoin(t, h, a2, 2)
	m := recv(t, a2)
	if m.Type != protocol.TypeReplay || len(m.Ops) != 3 || m.Ops[0].Seq != 3 || m.Seq != 5 {
		t.Fatalf("want replay of ops 3..5, got %+v", m)
	}
	if code := waitClosed(t, a); code != protocol.CloseReplaced {
		t.Fatalf("ghost connection closed with %d, want %d", code, protocol.CloseReplaced)
	}
	// Ben is not told that Asha left and came back.
	expectNothing(t, b, 50*time.Millisecond)
}

func TestWelcomeWhenHistoryTooShort(t *testing.T) {
	cfg := testConfig()
	cfg.HistorySize = 3
	h := newTestHub(t, cfg, nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, h, a, 0)
	recv(t, a)
	for i := uint64(1); i <= 10; i++ {
		sendOp(r, a, i, createNote(fmt.Sprintf("n%d", i)))
	}
	for range 10 {
		recvType(t, a, protocol.TypeOp)
	}

	a2 := newTestClient(h, "asha", "r1", "sess-aaaa")
	mustJoin(t, h, a2, 2) // ops 3..7 are no longer in the history
	m := recv(t, a2)
	if m.Type != protocol.TypeWelcome || m.Seq != 10 || len(m.Board.Notes) != 10 {
		t.Fatalf("want full welcome at seq 10, got type=%s seq=%d", m.Type, m.Seq)
	}
}

func TestSessionOfAnotherUserIsRefused(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	mustJoin(t, h, newTestClient(h, "asha", "r1", "sess-aaaa"), 0)
	_, err := h.Join(context.Background(), "r1", newTestClient(h, "mallory", "r1", "sess-aaaa"), 0)
	if !errors.Is(err, ErrSessionTaken) {
		t.Fatalf("err = %v, want ErrSessionTaken", err)
	}
}

// The headline test: one client that never reads cannot slow anyone else
// down. It is disconnected with 4008 and everyone else gets every op.
func TestSlowClientIsDisconnectedOthersUnaffected(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	fast := newTestClient(h, "fast", "r1", "sess-fast")
	fast.q = newSendQueue(256) // plenty of room: this client keeps up
	slow := newTestClient(h, "slow", "r1", "sess-slow")
	slow.q = newSendQueue(8) // and this one never reads, so it fills after 8 messages
	r := mustJoin(t, h, fast, 0)
	mustJoin(t, h, slow, 0)

	for i := uint64(1); i <= 50; i++ {
		sendOp(r, fast, i, createNote(fmt.Sprintf("n%d", i)))
	}

	if code := waitClosed(t, slow); code != protocol.CloseTooSlow {
		t.Fatalf("slow client closed with %d, want %d", code, protocol.CloseTooSlow)
	}
	// The fast client got all 50 ops, in order, plus the news that slow left.
	next, sawLeft := uint64(1), false
	for next <= 50 {
		switch m := recv(t, fast); m.Type {
		case protocol.TypeOp:
			if m.Seq != next {
				t.Fatalf("fast client got seq %d, want %d", m.Seq, next)
			}
			next++
		case protocol.TypeUserLeft:
			sawLeft = m.Member.Session == "sess-slow"
		}
	}
	if !sawLeft {
		t.Fatal("fast client was not told that the slow client left")
	}
}

func TestPresenceIsCoalesced(t *testing.T) {
	cfg := testConfig()
	cfg.PresenceInterval = 50 * time.Millisecond
	h := newTestHub(t, cfg, nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, h, a, 0)
	recv(t, a)

	for i := range 20 {
		r.submit(a, protocol.Inbound{Type: protocol.TypeCursor, X: float64(i), Y: 1})
	}
	select {
	case <-a.q.wake:
	case <-time.After(waitTime):
		t.Fatal("no presence message")
	}
	// Give the room time to publish the final position too.
	time.Sleep(2 * cfg.PresenceInterval)
	msg := a.q.takeEphemeral()
	want := `"cursor":{"x":19,"y":1}`
	if msg == nil || !strings.Contains(string(msg), want) {
		t.Fatalf("presence = %s, want it to contain %s", msg, want)
	}
}

func TestRoomFull(t *testing.T) {
	cfg := testConfig()
	cfg.MaxRoomMembers = 2
	h := newTestHub(t, cfg, nil)
	mustJoin(t, h, newTestClient(h, "a", "r1", "sess-aaaa"), 0)
	mustJoin(t, h, newTestClient(h, "b", "r1", "sess-bbbb"), 0)
	_, err := h.Join(context.Background(), "r1", newTestClient(h, "c", "r1", "sess-cccc"), 0)
	if !errors.Is(err, ErrRoomFull) {
		t.Fatalf("err = %v, want ErrRoomFull", err)
	}
}

func TestIdleRoomSavesAndReloads(t *testing.T) {
	cfg := testConfig()
	cfg.IdleTimeout = 50 * time.Millisecond
	st := store.NewMemory()
	h := newTestHub(t, cfg, st)

	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, h, a, 0)
	recv(t, a)
	sendOp(r, a, 1, createNote("n1"))
	sendOp(r, a, 2, moveNote("n1", 300, 400))
	recvType(t, a, protocol.TypeOp)
	recvType(t, a, protocol.TypeOp)
	r.leave(a)

	eventually(t, "idle room to close", func() bool { return h.roomCount() == 0 })

	// A new visitor gets a new Room, loaded from storage.
	b := newTestClient(h, "ben", "r1", "sess-bbbb")
	mustJoin(t, h, b, 0)
	m := recv(t, b)
	if m.Seq != 2 || m.Board.Notes["n1"] == nil || m.Board.Notes["n1"].X != 300 {
		t.Fatalf("reloaded room: seq=%d board=%+v", m.Seq, m.Board)
	}
}

func TestShutdownAsksClientsToReconnectAndSaves(t *testing.T) {
	st := store.NewMemory()
	h := NewHub(testConfig(), st, quietLogger())
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, h, a, 0)
	recv(t, a)
	sendOp(r, a, 1, createNote("n1"))
	recvType(t, a, protocol.TypeOp)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if m := recv(t, a); m.Type != protocol.TypeReconnect || m.AfterMs < 500 {
		t.Fatalf("want reconnect with a delay, got %+v", m)
	}
	if code := waitClosed(t, a); code != protocol.CloseServerRestart {
		t.Fatalf("closed with %d, want %d", code, protocol.CloseServerRestart)
	}
	b, _, err := st.LoadRoom(ctx, "r1")
	if err != nil || b.Seq != 1 {
		t.Fatalf("saved seq = %d (err %v), want a snapshot at seq 1", b.Seq, err)
	}
	if _, err := h.Join(ctx, "r1", newTestClient(h, "ben", "r1", "sess-bbbb"), 0); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("join after shutdown: err = %v, want ErrShuttingDown", err)
	}
}

func TestLoadSnapshotPlusTail(t *testing.T) {
	st := store.NewMemory()
	ctx := context.Background()
	var ops []board.SeqOp
	for seq := uint64(1); seq <= 4; seq++ {
		ops = append(ops, board.SeqOp{Seq: seq, User: "x", From: "sess-xxxx", ClientSeq: seq, Op: createNote(fmt.Sprintf("n%d", seq))})
	}
	// Write the room's history as a previous server process would have.
	prev, err := st.AcquireLease(ctx, "r1", "previous-process", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	st.AppendOps(ctx, prev, ops)
	snap := board.New()
	snap.ApplyAll(ops[:2])
	data, _ := json.Marshal(snap)
	st.SaveSnapshot(ctx, prev, 2, data)
	st.ReleaseLease(ctx, prev) // that process shut down cleanly

	h := newTestHub(t, testConfig(), st)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	mustJoin(t, h, a, 3) // a saw up to op 3 before the server restarted
	m := recv(t, a)
	if m.Type != protocol.TypeReplay || m.Seq != 4 || len(m.Ops) != 1 || m.Ops[0].Seq != 4 {
		t.Fatalf("want replay of op 4, got %+v", m)
	}
}

// Many clients sending at once, under the race detector: everyone must end
// with exactly the board the server has.
func TestConcurrentClientsConverge(t *testing.T) {
	cfg := testConfig()
	cfg.SendBuffer = 4096
	h := newTestHub(t, cfg, nil)
	const clients, opsEach = 8, 40

	var all []*Client
	var room *Room
	for i := range clients {
		c := newTestClient(h, fmt.Sprintf("u%d", i), "r1", fmt.Sprintf("sess-%04d", i))
		room = mustJoin(t, h, c, 0)
		all = append(all, c)
	}

	var wg sync.WaitGroup
	for i, c := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("n%d", i)
			sendOp(room, c, 1, createNote(id))
			for j := uint64(2); j <= opsEach; j++ {
				// Everyone also moves everyone else's notes, to create conflicts.
				target := fmt.Sprintf("n%d", (i+int(j))%clients)
				sendOp(room, c, j, moveNote(target, float64(i), float64(j)))
			}
		}()
	}
	wg.Wait()

	// Each client rebuilds the board from the op stream it received.
	boards := make([]*board.Board, clients)
	for i, c := range all {
		b := board.New()
		deadline := time.After(waitTime)
	loop:
		for {
			select {
			case data := <-c.q.reliable:
				var m protocol.ServerMessage
				json.Unmarshal(data, &m)
				if m.Type == protocol.TypeOp {
					if err := b.Apply(m.Seq, *m.Op); err != nil {
						t.Fatalf("client %d: %v", i, err)
					}
				}
			case <-deadline:
				break loop
			case <-time.After(100 * time.Millisecond):
				break loop
			}
		}
		boards[i] = b
	}
	for i := 1; i < clients; i++ {
		if !reflect.DeepEqual(boards[0], boards[i]) {
			t.Fatalf("client %d ended with a different board than client 0", i)
		}
	}
	if boards[0].Seq == 0 {
		t.Fatal("no ops were applied")
	}
}

func TestOpLatencyIsRecorded(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	a := newTestClient(h, "asha", "r1", "sess-aaaa")
	r := mustJoin(t, h, a, 0)
	recv(t, a)
	before := metrics.OpLatency.Count()
	sendOp(r, a, 1, createNote("n1"))
	recvType(t, a, protocol.TypeOp)
	if metrics.OpLatency.Count() != before+1 {
		t.Fatal("applying an op should record one latency observation")
	}
}

// Viewers see everything live but cannot change the board, whatever their
// page sends.
func TestViewerCannotEdit(t *testing.T) {
	h := newTestHub(t, testConfig(), nil)
	viewer := NewClient(nil, "dev", "r1", auth.RoleViewer, h.cfg, h.log)
	viewer.session = "sess-view"
	editor := newTestClient(h, "carol", "r1", "sess-edit")
	r := mustJoin(t, h, viewer, 0)
	mustJoin(t, h, editor, 0)
	if m := recv(t, viewer); m.You.Role != auth.RoleViewer {
		t.Fatalf("welcome should tell the page its role, got %+v", m.You)
	}
	recv(t, editor)

	sendOp(r, viewer, 1, createNote("n1"))
	if m := recvType(t, viewer, protocol.TypeOpRejected); m.Reason != "forbidden" {
		t.Fatalf("viewer op: got %+v, want op_rejected forbidden", m)
	}
	// The editor's op still works, and the viewer receives it.
	sendOp(r, editor, 1, createNote("n2"))
	if m := recvType(t, viewer, protocol.TypeOp); m.Seq != 1 || m.Op.ID != "n2" {
		t.Fatalf("viewer should see the editor's op as seq 1, got %+v", m)
	}
	// Viewers may still move their cursor.
	r.submit(viewer, protocol.Inbound{Type: protocol.TypeCursor, X: 5, Y: 5})
	eventually(t, "viewer cursor to be published", func() bool {
		msg := editor.q.takeEphemeral()
		return msg != nil && strings.Contains(string(msg), `"user":"dev"`) && strings.Contains(string(msg), `"cursor"`)
	})
}
