package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/board"
)

// accountsStorage is accounts.Store plus what the test needs to "use" a room.
type accountsStorage interface {
	accounts.Store
	storage
}

// runAccountsContract checks accounts storage. memory_test.go and
// postgres_test.go both call it. prefix keeps names unique across runs.
func runAccountsContract(t *testing.T, s accountsStorage, prefix string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	name := func(n string) string { return prefix + n }

	t.Run("users: usernames are unique regardless of case", func(t *testing.T) {
		u, err := s.CreateUser(ctx, name("Asha"), "hash-1")
		if err != nil || u.ID == 0 || u.Username != name("Asha") {
			t.Fatalf("create: %+v, %v", u, err)
		}
		if _, err := s.CreateUser(ctx, name("asha"), "hash-2"); !errors.Is(err, accounts.ErrUsernameTaken) {
			t.Fatalf("same name, other case: err = %v, want ErrUsernameTaken", err)
		}
		got, hash, err := s.UserByName(ctx, name("ASHA"))
		if err != nil || got.ID != u.ID || got.Username != name("Asha") || hash != "hash-1" {
			t.Fatalf("lookup: %+v %q %v", got, hash, err)
		}
		if _, _, err := s.UserByName(ctx, name("nobody")); !errors.Is(err, accounts.ErrNotFound) {
			t.Fatalf("unknown user: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("sessions: expire and can be deleted", func(t *testing.T) {
		u, _ := s.CreateUser(ctx, name("ben"), "h")
		token := []byte(fmt.Sprintf("%32s", name("token")))
		now := time.Now()
		if err := s.CreateSession(ctx, token, u.ID, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.SessionUser(ctx, token, now); err != nil || got.ID != u.ID {
			t.Fatalf("session lookup: %+v %v", got, err)
		}
		if _, err := s.SessionUser(ctx, token, now.Add(2*time.Hour)); !errors.Is(err, accounts.ErrNotFound) {
			t.Fatalf("expired session: err = %v, want ErrNotFound", err)
		}
		if err := s.DeleteSession(ctx, token); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SessionUser(ctx, token, now); !errors.Is(err, accounts.ErrNotFound) {
			t.Fatalf("deleted session: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("rooms: create once; a used room cannot be claimed", func(t *testing.T) {
		owner, _ := s.CreateUser(ctx, name("owner"), "h")
		room := name("private-room")
		if r, err := s.Room(ctx, room); err != nil || r.Exists {
			t.Fatalf("unknown room: %+v %v", r, err)
		}
		if err := s.CreateRoom(ctx, room, owner.ID, true); err != nil {
			t.Fatal(err)
		}
		r, err := s.Room(ctx, room)
		if err != nil || !r.Exists || r.OwnerID != owner.ID || r.OwnerName != name("owner") || !r.Private {
			t.Fatalf("created room: %+v %v", r, err)
		}
		if err := s.CreateRoom(ctx, room, owner.ID, false); !errors.Is(err, accounts.ErrRoomExists) {
			t.Fatalf("create twice: err = %v, want ErrRoomExists", err)
		}

		// A room people already used without an owner cannot be taken over.
		used := name("used-room")
		l, err := s.AcquireLease(ctx, used, "test", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		op := board.SeqOp{Seq: 1, User: "x", From: "s", ClientSeq: 1,
			Op: board.Op{Kind: board.KindCreate, ID: "n1", Color: "blue"}}
		if err := s.AppendOps(ctx, l, []board.SeqOp{op}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRoom(ctx, used, owner.ID, true); !errors.Is(err, accounts.ErrRoomExists) {
			t.Fatalf("claiming a used room: err = %v, want ErrRoomExists", err)
		}
		if r, _ := s.Room(ctx, used); !r.Exists || r.OwnerID != 0 {
			t.Fatalf("used room: %+v, want it to exist with no owner", r)
		}
	})

	t.Run("members: invite, change role, list, remove", func(t *testing.T) {
		owner, _ := s.CreateUser(ctx, name("own2"), "h")
		carol, _ := s.CreateUser(ctx, name("carol"), "h")
		dev, _ := s.CreateUser(ctx, name("dev"), "h")
		room := name("team")
		if err := s.CreateRoom(ctx, room, owner.ID, true); err != nil {
			t.Fatal(err)
		}
		s.SetMember(ctx, room, carol.ID, "editor")
		s.SetMember(ctx, room, dev.ID, "editor")
		s.SetMember(ctx, room, dev.ID, "viewer") // change of role
		if role, err := s.MemberRole(ctx, room, dev.ID); err != nil || role != "viewer" {
			t.Fatalf("dev's role = %q (%v), want viewer", role, err)
		}
		members, err := s.Members(ctx, room)
		if err != nil || len(members) != 2 || members[0].Username != name("carol") || members[1].Role != "viewer" {
			t.Fatalf("members = %+v (%v)", members, err)
		}
		rooms, err := s.UserRooms(ctx, owner.ID)
		if err != nil || len(rooms) != 1 || rooms[0].Role != "owner" || !rooms[0].Private {
			t.Fatalf("owner's rooms = %+v (%v)", rooms, err)
		}
		if rooms, _ := s.UserRooms(ctx, dev.ID); len(rooms) != 1 || rooms[0].Role != "viewer" {
			t.Fatalf("dev's rooms = %+v", rooms)
		}
		if err := s.RemoveMember(ctx, room, dev.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MemberRole(ctx, room, dev.ID); !errors.Is(err, accounts.ErrNotFound) {
			t.Fatalf("removed member: err = %v, want ErrNotFound", err)
		}
	})
}
