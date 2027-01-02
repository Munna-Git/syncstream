// Package protocol defines the messages sent over a WebSocket between a
// browser and the server. docs/protocol.md describes the same contract in
// prose; keep the two in step.
//
// Every message is a JSON object with a "type" field.
package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/Munna-Git/syncstream/internal/board"
)

// Client → server message types.
const (
	TypeHello  = "hello"
	TypeOp     = "op"
	TypeCursor = "cursor"
)

// Server → client message types (TypeOp is used in both directions).
const (
	TypeWelcome    = "welcome"
	TypeReplay     = "replay"
	TypeOpRejected = "op_rejected"
	TypePresence   = "presence"
	TypeUserJoined = "user_joined"
	TypeUserLeft   = "user_left"
	TypeReconnect  = "reconnect"
)

// WebSocket close codes. 1000-2999 are defined by the WebSocket standard;
// 4000-4999 are free for applications to use.
const (
	CloseNormal        = 1000
	CloseServerRestart = 1012 // standard "service restart": reconnect shortly
	CloseTryAgainLater = 1013 // standard "try again later": temporary problem
	CloseBadToken      = 4001 // get a new token, then reconnect
	CloseBadMessage    = 4002 // the client broke the protocol; do not retry blindly
	CloseReplaced      = 4003 // the same session connected again; this connection is stale
	CloseTooSlow       = 4008 // the client could not keep up; reconnect and catch up
	CloseRoomFull      = 4013
	CloseRateLimited   = 4029
)

// MaxMessageBytes is the largest message a client may send.
const MaxMessageBytes = 16 << 10

var sessionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,40}$`)

// ErrBadMessage wraps every decoding and validation error.
var ErrBadMessage = errors.New("bad message")

// Inbound is any message a client can send. Only the fields that belong to
// Type are filled.
type Inbound struct {
	Type      string    `json:"type"`
	Session   string    `json:"session,omitempty"`    // hello: random ID chosen once per page load
	LastSeq   uint64    `json:"last_seq,omitempty"`   // hello: last seq this page has seen (0 if new)
	ClientSeq uint64    `json:"client_seq,omitempty"` // op: sender's own counter, starts at 1
	Op        *board.Op `json:"op,omitempty"`         // op
	X         float64   `json:"x,omitempty"`          // cursor
	Y         float64   `json:"y,omitempty"`          // cursor
}

// DecodeInbound parses and validates one client message.
func DecodeInbound(data []byte) (Inbound, error) {
	var in Inbound
	if err := json.Unmarshal(data, &in); err != nil {
		return Inbound{}, fmt.Errorf("%w: %v", ErrBadMessage, err)
	}
	switch in.Type {
	case TypeHello:
		if !sessionPattern.MatchString(in.Session) {
			return Inbound{}, fmt.Errorf("%w: session must be 8-40 letters, digits, - or _", ErrBadMessage)
		}
	case TypeOp:
		if in.Op == nil || in.ClientSeq == 0 {
			return Inbound{}, fmt.Errorf("%w: op needs op and client_seq", ErrBadMessage)
		}
		if err := in.Op.Validate(); err != nil {
			return Inbound{}, fmt.Errorf("%w: %v", ErrBadMessage, err)
		}
	case TypeCursor:
		if err := board.CheckPosition(in.X, in.Y); err != nil {
			return Inbound{}, fmt.Errorf("%w: %v", ErrBadMessage, err)
		}
	default:
		return Inbound{}, fmt.Errorf("%w: unknown type %q", ErrBadMessage, in.Type)
	}
	return in, nil
}

// Point is a cursor position on the board.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Member is one connected page in a room.
type Member struct {
	Session string `json:"session"`
	User    string `json:"user"`
	Role    string `json:"role,omitempty"`   // owner, editor or viewer
	Cursor  *Point `json:"cursor,omitempty"` // nil until the member moves the mouse
}

// Outbound message shapes. Use the constructor functions below rather than
// building these by hand, so Type is always set.
type (
	WelcomeMsg struct {
		Type    string       `json:"type"`
		You     Member       `json:"you"`
		Seq     uint64       `json:"seq"`
		Board   *board.Board `json:"board"`
		Members []Member     `json:"members"`
	}
	ReplayMsg struct {
		Type    string        `json:"type"`
		You     Member        `json:"you"`
		Seq     uint64        `json:"seq"`
		Ops     []board.SeqOp `json:"ops"`
		Members []Member      `json:"members"`
	}
	OpMsg struct {
		Type string `json:"type"`
		board.SeqOp
	}
	OpRejectedMsg struct {
		Type      string `json:"type"`
		ClientSeq uint64 `json:"client_seq"`
		Reason    string `json:"reason"`
	}
	PresenceMsg struct {
		Type    string   `json:"type"`
		Members []Member `json:"members"`
	}
	MemberMsg struct {
		Type   string `json:"type"`
		Member Member `json:"member"`
	}
	ReconnectMsg struct {
		Type    string `json:"type"`
		AfterMs int    `json:"after_ms"`
	}
)

// Welcome is the full room state for a page that is new or too far behind.
func Welcome(you Member, b *board.Board, members []Member) []byte {
	return encode(WelcomeMsg{Type: TypeWelcome, You: you, Seq: b.Seq, Board: b, Members: members})
}

// Replay is the list of ops a reconnecting page missed.
func Replay(you Member, seq uint64, ops []board.SeqOp, members []Member) []byte {
	if ops == nil {
		ops = []board.SeqOp{}
	}
	return encode(ReplayMsg{Type: TypeReplay, You: you, Seq: seq, Ops: ops, Members: members})
}

// Op is one accepted op, sent to everyone in the room including the sender.
func Op(so board.SeqOp) []byte { return encode(OpMsg{Type: TypeOp, SeqOp: so}) }

// OpRejected tells only the sender that its op was not applied. Reasons:
// not_found, exists, board_full, invalid, forbidden (a viewer tried to edit).
func OpRejected(clientSeq uint64, reason string) []byte {
	return encode(OpRejectedMsg{Type: TypeOpRejected, ClientSeq: clientSeq, Reason: reason})
}

// Presence is the latest cursor of every member.
func Presence(members []Member) []byte {
	return encode(PresenceMsg{Type: TypePresence, Members: members})
}

// UserJoined and UserLeft announce membership changes.
func UserJoined(m Member) []byte { return encode(MemberMsg{Type: TypeUserJoined, Member: m}) }
func UserLeft(m Member) []byte   { return encode(MemberMsg{Type: TypeUserLeft, Member: m}) }

// Reconnect asks the page to reconnect after a delay because the server is restarting.
func Reconnect(afterMs int) []byte {
	return encode(ReconnectMsg{Type: TypeReconnect, AfterMs: afterMs})
}

// encode marshals an outbound message. It cannot fail for these types: they
// contain only strings, integers, and floats that were validated as finite,
// so a failure would be a programming error.
func encode(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("protocol: encode %T: %v", v, err))
	}
	return data
}

// ServerMessage has every field of every server message. Go clients (the
// tests and the load generator) decode into it and switch on Type.
type ServerMessage struct {
	Type      string        `json:"type"`
	You       *Member       `json:"you,omitempty"`
	Seq       uint64        `json:"seq,omitempty"`
	Board     *board.Board  `json:"board,omitempty"`
	Ops       []board.SeqOp `json:"ops,omitempty"`
	Members   []Member      `json:"members,omitempty"`
	Member    *Member       `json:"member,omitempty"`
	User      string        `json:"user,omitempty"`
	From      string        `json:"from,omitempty"`
	ClientSeq uint64        `json:"client_seq,omitempty"`
	Op        *board.Op     `json:"op,omitempty"`
	Reason    string        `json:"reason,omitempty"`
	AfterMs   int           `json:"after_ms,omitempty"`
}
