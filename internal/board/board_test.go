package board

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

func create(id string) Op {
	return Op{Kind: KindCreate, ID: id, X: 10, Y: 20, Text: "hi", Color: "yellow"}
}

func TestApplyRules(t *testing.T) {
	tests := []struct {
		name    string
		setup   []Op
		op      Op
		wantErr error
	}{
		{"create", nil, create("a"), nil},
		{"create duplicate", []Op{create("a")}, create("a"), ErrExists},
		{"move", []Op{create("a")}, Op{Kind: KindMove, ID: "a", X: 1, Y: 2}, nil},
		{"move missing", nil, Op{Kind: KindMove, ID: "a"}, ErrNotFound},
		{"edit", []Op{create("a")}, Op{Kind: KindEdit, ID: "a", Text: "new"}, nil},
		{"edit deleted", []Op{create("a"), {Kind: KindDelete, ID: "a"}}, Op{Kind: KindEdit, ID: "a"}, ErrNotFound},
		{"delete", []Op{create("a")}, Op{Kind: KindDelete, ID: "a"}, nil},
		{"delete twice", []Op{create("a"), {Kind: KindDelete, ID: "a"}}, Op{Kind: KindDelete, ID: "a"}, ErrNotFound},
		{"unknown kind", nil, Op{Kind: "note.paint", ID: "a"}, ErrInvalid},
		{"bad id", nil, Op{Kind: KindDelete, ID: "has space"}, ErrInvalid},
		{"bad color", nil, Op{Kind: KindCreate, ID: "a", Color: "black"}, ErrInvalid},
		{"out of range", nil, Op{Kind: KindCreate, ID: "a", X: MaxCoord + 1, Color: "blue"}, ErrInvalid},
		{"NaN", []Op{create("a")}, Op{Kind: KindMove, ID: "a", X: math.NaN()}, ErrInvalid},
		{"text too long", []Op{create("a")}, Op{Kind: KindEdit, ID: "a", Text: strings.Repeat("é", MaxTextRunes+1)}, ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := New()
			for _, op := range tt.setup {
				if err := b.Apply(b.Seq+1, op); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			before := b.Seq
			err := b.Apply(b.Seq+1, tt.op)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err != nil && b.Seq != before {
				t.Errorf("rejected op changed Seq from %d to %d", before, b.Seq)
			}
			if err == nil && b.Seq != before+1 {
				t.Errorf("accepted op: Seq = %d, want %d", b.Seq, before+1)
			}
		})
	}
}

func TestApplyRejectsWrongSeq(t *testing.T) {
	b := New()
	if err := b.Apply(2, create("a")); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("err = %v, want ErrOutOfOrder", err)
	}
	if len(b.Notes) != 0 {
		t.Fatal("board changed after out-of-order op")
	}
}

func TestBoardFull(t *testing.T) {
	b := New()
	for i := range MaxNotes {
		if err := b.Apply(b.Seq+1, create(fmt.Sprintf("n%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Apply(b.Seq+1, create("one-more")); !errors.Is(err, ErrFull) {
		t.Fatalf("err = %v, want ErrFull", err)
	}
}

// randomOps produces a stream of mostly-valid, sometimes-invalid ops.
func randomOps(r *rand.Rand, n int) []Op {
	ids := []string{"a", "b", "c", "d", "e"}
	kinds := []string{KindCreate, KindMove, KindEdit, KindDelete}
	ops := make([]Op, n)
	for i := range ops {
		ops[i] = Op{
			Kind:  kinds[r.Intn(len(kinds))],
			ID:    ids[r.Intn(len(ids))],
			X:     float64(r.Intn(1000)),
			Y:     float64(r.Intn(1000)),
			Text:  fmt.Sprintf("t%d", i),
			Color: "green",
		}
	}
	return ops
}

// The core property of the whole system: the same ops in the same order
// always give the same board.
func TestDeterminism(t *testing.T) {
	ops := randomOps(rand.New(rand.NewSource(42)), 2000)

	run := func() (*Board, []SeqOp) {
		b := New()
		var accepted []SeqOp
		for _, op := range ops {
			if b.Apply(b.Seq+1, op) == nil {
				accepted = append(accepted, SeqOp{Seq: b.Seq, Op: op})
			}
		}
		return b, accepted
	}
	b1, accepted := run()
	b2, _ := run()
	if !reflect.DeepEqual(b1, b2) {
		t.Fatal("two runs over the same ops produced different boards")
	}

	// Rebuilding from the accepted log alone must give the same board too.
	b3 := New()
	if _, err := b3.ApplyAll(accepted); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(b1, b3) {
		t.Fatal("rebuilding from the op log produced a different board")
	}
}

// Snapshot + the ops after it must equal the live board. This is exactly
// what happens when a room is loaded from storage.
func TestSnapshotPlusTail(t *testing.T) {
	ops := randomOps(rand.New(rand.NewSource(7)), 500)
	live := New()
	var log []SeqOp
	var snapshot []byte
	for i, op := range ops {
		if live.Apply(live.Seq+1, op) == nil {
			log = append(log, SeqOp{Seq: live.Seq, Op: op})
		}
		if i == 250 {
			snapshot, _ = json.Marshal(live)
		}
	}

	restored := New()
	if err := json.Unmarshal(snapshot, restored); err != nil {
		t.Fatal(err)
	}
	var tail []SeqOp
	for _, so := range log {
		if so.Seq > restored.Seq {
			tail = append(tail, so)
		}
	}
	if _, err := restored.ApplyAll(tail); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(live, restored) {
		t.Fatal("snapshot + tail does not match the live board")
	}
}

func TestApplyAllStopsAtGap(t *testing.T) {
	b := New()
	n, err := b.ApplyAll([]SeqOp{
		{Seq: 1, Op: create("a")},
		{Seq: 3, Op: create("b")}, // seq 2 is missing
	})
	if n != 1 || !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("n=%d err=%v, want 1 and ErrOutOfOrder", n, err)
	}
	if b.Seq != 1 {
		t.Fatalf("Seq = %d, want 1", b.Seq)
	}
}
