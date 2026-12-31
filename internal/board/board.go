// Package board is the shared whiteboard: sticky notes and the operations
// that change them.
//
// It is pure logic: no network, no database, no goroutines, no clocks. Given
// the same starting board and the same operations in the same order, Apply
// always produces the same result. That property (determinism) is what lets
// every client and the server agree on the board, and what lets us rebuild a
// board from a snapshot plus the operations saved after it.
package board

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"unicode/utf8"
)

// Operation kinds.
const (
	KindCreate = "note.create"
	KindMove   = "note.move"
	KindEdit   = "note.edit"
	KindDelete = "note.delete"
)

// Limits that keep one board (and one message) a sensible size.
const (
	MaxNotes     = 500
	MaxTextRunes = 500
	MaxCoord     = 10000.0
)

// Colors a note may have.
var Colors = map[string]bool{
	"yellow": true, "pink": true, "blue": true, "green": true, "purple": true, "orange": true,
}

// Errors returned by Validate and Apply.
var (
	ErrInvalid    = errors.New("invalid operation")
	ErrNotFound   = errors.New("note not found")
	ErrExists     = errors.New("note already exists")
	ErrFull       = errors.New("board is full")
	ErrOutOfOrder = errors.New("sequence number is not the next one")
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// Note is one sticky note.
type Note struct {
	ID         string  `json:"id"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	Text       string  `json:"text"`
	Color      string  `json:"color"`
	UpdatedSeq uint64  `json:"updated_seq"` // seq of the last op that changed this note
}

// Op is one change to the board, as sent by a client. Which fields matter
// depends on Kind: create uses all of them, move uses ID/X/Y, edit uses
// ID/Text, delete uses ID.
type Op struct {
	Kind  string  `json:"kind"`
	ID    string  `json:"id"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Text  string  `json:"text"`
	Color string  `json:"color"`
}

// SeqOp is an Op after the server accepted it: it now has a sequence number
// and records who sent it. This is what gets broadcast and saved.
type SeqOp struct {
	Seq       uint64 `json:"seq"`
	User      string `json:"user"`
	From      string `json:"from"`       // session ID of the sender
	ClientSeq uint64 `json:"client_seq"` // the sender's own counter, so it can match the echo
	Op        Op     `json:"op"`
}

// Board is the full state of one room's whiteboard.
type Board struct {
	Seq   uint64           `json:"seq"` // seq of the last applied op; 0 for a new board
	Notes map[string]*Note `json:"notes"`
}

// New returns an empty board.
func New() *Board {
	return &Board{Notes: make(map[string]*Note)}
}

// Validate checks everything about op that does not depend on the board's
// current state. The server runs it in each connection's read goroutine, so
// this work happens in parallel and never slows down the room.
func (op Op) Validate() error {
	if !idPattern.MatchString(op.ID) {
		return fmt.Errorf("%w: id must be 1-40 letters, digits, - or _", ErrInvalid)
	}
	switch op.Kind {
	case KindCreate:
		if err := checkPosition(op.X, op.Y); err != nil {
			return err
		}
		if err := checkText(op.Text); err != nil {
			return err
		}
		if !Colors[op.Color] {
			return fmt.Errorf("%w: unknown color %q", ErrInvalid, op.Color)
		}
	case KindMove:
		return checkPosition(op.X, op.Y)
	case KindEdit:
		return checkText(op.Text)
	case KindDelete:
		// Only the ID matters.
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrInvalid, op.Kind)
	}
	return nil
}

// CheckPosition reports whether (x, y) is a usable board position.
// It is also used to validate cursor positions.
func CheckPosition(x, y float64) error { return checkPosition(x, y) }

func checkPosition(x, y float64) error {
	for _, v := range []float64{x, y} {
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > MaxCoord {
			return fmt.Errorf("%w: position out of range", ErrInvalid)
		}
	}
	return nil
}

func checkText(s string) error {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxTextRunes {
		return fmt.Errorf("%w: text must be valid UTF-8 and at most %d characters", ErrInvalid, MaxTextRunes)
	}
	return nil
}

// Apply changes the board by op and records seq as the board's new sequence
// number. seq must be exactly b.Seq+1.
//
// Apply is all-or-nothing: if it returns an error the board is unchanged, so
// a rejected op never uses up a sequence number.
func (b *Board) Apply(seq uint64, op Op) error {
	if seq != b.Seq+1 {
		return fmt.Errorf("%w: have %d, got %d", ErrOutOfOrder, b.Seq, seq)
	}
	if err := op.Validate(); err != nil {
		return err
	}

	// Check first, change after: nothing below this switch can fail.
	n, exists := b.Notes[op.ID]
	switch op.Kind {
	case KindCreate:
		if exists {
			return ErrExists
		}
		if len(b.Notes) >= MaxNotes {
			return ErrFull
		}
	default:
		if !exists {
			return ErrNotFound
		}
	}

	switch op.Kind {
	case KindCreate:
		b.Notes[op.ID] = &Note{ID: op.ID, X: op.X, Y: op.Y, Text: op.Text, Color: op.Color, UpdatedSeq: seq}
	case KindMove:
		n.X, n.Y, n.UpdatedSeq = op.X, op.Y, seq
	case KindEdit:
		n.Text, n.UpdatedSeq = op.Text, seq
	case KindDelete:
		delete(b.Notes, op.ID)
	}
	b.Seq = seq
	return nil
}

// ApplyAll applies saved ops in order, as when a room is rebuilt from
// storage. It stops at the first op that fails (for example a gap in the
// sequence numbers) and reports how many were applied.
func (b *Board) ApplyAll(ops []SeqOp) (int, error) {
	for i, so := range ops {
		if err := b.Apply(so.Seq, so.Op); err != nil {
			return i, fmt.Errorf("op seq %d: %w", so.Seq, err)
		}
	}
	return len(ops), nil
}
