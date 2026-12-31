package realtime

import (
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
)

func TestHistory(t *testing.T) {
	h := newHistory(3)
	if _, ok := h.since(0, 0); !ok {
		t.Fatal("since(0,0) on an empty history should be ok with no ops")
	}
	for seq := uint64(1); seq <= 5; seq++ { // keeps only 3, 4, 5
		h.add(board.SeqOp{Seq: seq})
	}
	tests := []struct {
		after  uint64
		want   []uint64
		wantOK bool
	}{
		{5, nil, true},         // up to date
		{4, []uint64{5}, true}, // missed one
		{2, []uint64{3, 4, 5}, true},
		{1, nil, false}, // op 2 is gone: needs the full board
		{9, nil, false}, // client claims to be ahead of the server
	}
	for _, tt := range tests {
		ops, ok := h.since(tt.after, 5)
		if ok != tt.wantOK || len(ops) != len(tt.want) {
			t.Fatalf("since(%d) = %v, %v; want %v, %v", tt.after, ops, ok, tt.want, tt.wantOK)
		}
		for i, op := range ops {
			if op.Seq != tt.want[i] {
				t.Fatalf("since(%d)[%d] = %d, want %d", tt.after, i, op.Seq, tt.want[i])
			}
		}
	}
}

func TestTokenBucket(t *testing.T) {
	now := time.Unix(0, 0)
	b := newTokenBucket(10, 5, now) // 10 per second, bursts of 5
	for i := range 5 {
		if !b.allow(now) {
			t.Fatalf("burst message %d refused", i)
		}
	}
	if b.allow(now) {
		t.Fatal("6th message in the same instant should be refused")
	}
	if !b.allow(now.Add(100 * time.Millisecond)) { // 0.1s × 10/s = 1 token back
		t.Fatal("a token should have refilled after 100ms")
	}
}

func TestSendQueueLanes(t *testing.T) {
	q := newSendQueue(2)
	if !q.push([]byte("a")) || !q.push([]byte("b")) {
		t.Fatal("pushes within capacity should succeed")
	}
	if q.push([]byte("c")) {
		t.Fatal("push beyond capacity should report full")
	}

	if q.setEphemeral([]byte("p1")) {
		t.Fatal("first presence message replaced nothing")
	}
	if !q.setEphemeral([]byte("p2")) {
		t.Fatal("second presence message should replace the first")
	}
	<-q.wake
	if got := string(q.takeEphemeral()); got != "p2" {
		t.Fatalf("ephemeral = %q, want only the newest, p2", got)
	}
	if q.takeEphemeral() != nil {
		t.Fatal("ephemeral slot should be empty after take")
	}

	q.close(4008, "slow", false)
	q.close(1000, "ignored", true) // only the first close counts
	if !q.closed() || q.closeCode != 4008 {
		t.Fatalf("closeCode = %d, want 4008", q.closeCode)
	}
}
