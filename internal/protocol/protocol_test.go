package protocol

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Munna-Git/syncstream/internal/board"
)

func TestDecodeInbound(t *testing.T) {
	valid := []string{
		`{"type":"hello","session":"abcd1234","last_seq":7}`,
		`{"type":"op","client_seq":1,"op":{"kind":"note.move","id":"n1","x":5,"y":6}}`,
		`{"type":"cursor","x":10.5,"y":-3}`,
	}
	for _, msg := range valid {
		if _, err := DecodeInbound([]byte(msg)); err != nil {
			t.Errorf("DecodeInbound(%s) = %v, want ok", msg, err)
		}
	}

	invalid := []string{
		`not json`,
		`{"type":"dance"}`,
		`{"type":"hello","session":"short"}`,
		`{"type":"op","client_seq":1}`,
		`{"type":"op","op":{"kind":"note.delete","id":"n1"}}`,
		`{"type":"op","client_seq":1,"op":{"kind":"note.create","id":"n1","color":"black"}}`,
		`{"type":"cursor","x":99999999,"y":0}`,
	}
	for _, msg := range invalid {
		if _, err := DecodeInbound([]byte(msg)); !errors.Is(err, ErrBadMessage) {
			t.Errorf("DecodeInbound(%s) = %v, want ErrBadMessage", msg, err)
		}
	}
}

func TestOutboundRoundTrip(t *testing.T) {
	so := board.SeqOp{Seq: 42, User: "asha", From: "sess-1234", ClientSeq: 3,
		Op: board.Op{Kind: board.KindMove, ID: "n1", X: 1, Y: 2}}

	var got ServerMessage
	if err := json.Unmarshal(Op(so), &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != TypeOp || got.Seq != 42 || got.From != "sess-1234" || got.ClientSeq != 3 || got.Op.ID != "n1" {
		t.Errorf("op message decoded as %+v", got)
	}

	// The op fields must be flat on the message, not nested under "SeqOp".
	if !strings.Contains(string(Op(so)), `"seq":42`) {
		t.Errorf("op message not flattened: %s", Op(so))
	}

	// An empty replay must encode ops as [] so JavaScript can loop over it.
	if !strings.Contains(string(Replay(Member{}, 5, nil, nil)), `"ops":[]`) {
		t.Error("empty replay should contain \"ops\":[]")
	}
}
