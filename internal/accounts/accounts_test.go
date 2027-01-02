package accounts_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/store"
)

// A low iteration count keeps tests fast; production uses DefaultIterations.
const testIterations = 1000

var ctx = context.Background()

func newService() *accounts.Service {
	return accounts.NewService(store.NewMemory(), testIterations)
}

func TestPasswordHashing(t *testing.T) {
	h1, _ := accounts.HashPassword("correct horse", testIterations)
	h2, _ := accounts.HashPassword("correct horse", testIterations)
	if h1 == h2 {
		t.Fatal("the same password should hash differently each time (random salt)")
	}
	if !strings.HasPrefix(h1, "pbkdf2-sha256$1000$") {
		t.Fatalf("unexpected format: %s", h1)
	}
	if !accounts.CheckPassword("correct horse", h1) {
		t.Fatal("right password rejected")
	}
	for _, bad := range []string{"wrong horse", "", "correct horse "} {
		if accounts.CheckPassword(bad, h1) {
			t.Fatalf("wrong password %q accepted", bad)
		}
	}
	if accounts.CheckPassword("x", "not-a-hash") {
		t.Fatal("garbage hash accepted")
	}
}

func TestSignUpValidation(t *testing.T) {
	s := newService()
	for _, tc := range []struct {
		user, pass string
		want       error
	}{
		{"asha", "short", accounts.ErrWeakPassword},
		{"has space", "long enough pass", accounts.ErrInvalidUsername},
		{"guest-asha", "long enough pass", accounts.ErrInvalidUsername},
		{"Guest-Asha", "long enough pass", accounts.ErrInvalidUsername},
	} {
		if _, err := s.SignUp(ctx, tc.user, tc.pass); !errors.Is(err, tc.want) {
			t.Errorf("SignUp(%q) err = %v, want %v", tc.user, err, tc.want)
		}
	}
	if _, err := s.SignUp(ctx, "asha", "long enough pass"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignUp(ctx, "ASHA", "another password"); !errors.Is(err, accounts.ErrUsernameTaken) {
		t.Fatalf("duplicate: err = %v, want ErrUsernameTaken", err)
	}
}

func TestLogInAndSessions(t *testing.T) {
	s := newService()
	u, _ := s.SignUp(ctx, "asha", "long enough pass")

	// Unknown user and wrong password give the same error.
	if _, _, err := s.LogIn(ctx, "nobody", "long enough pass"); !errors.Is(err, accounts.ErrBadCredentials) {
		t.Fatalf("unknown user: err = %v", err)
	}
	if _, _, err := s.LogIn(ctx, "asha", "wrong password"); !errors.Is(err, accounts.ErrBadCredentials) {
		t.Fatalf("wrong password: err = %v", err)
	}

	token, got, err := s.LogIn(ctx, "Asha", "long enough pass") // usernames ignore case
	if err != nil || got.ID != u.ID || len(token) < 40 {
		t.Fatalf("login: %+v, token %q, err %v", got, token, err)
	}
	if me, err := s.UserForSession(ctx, token); err != nil || me.Username != "asha" {
		t.Fatalf("session: %+v %v", me, err)
	}
	if err := s.LogOut(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserForSession(ctx, token); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("after logout: err = %v, want ErrNotFound", err)
	}
	if _, err := s.UserForSession(ctx, ""); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("empty token: err = %v", err)
	}
}

// The permission rules from the package comment, case by case.
func TestRoles(t *testing.T) {
	s := newService()
	owner, _ := s.SignUp(ctx, "owner", "long enough pass")
	editor, _ := s.SignUp(ctx, "carol", "long enough pass")
	viewer, _ := s.SignUp(ctx, "dev", "long enough pass")
	stranger, _ := s.SignUp(ctx, "eve", "long enough pass")

	if err := s.CreateRoom(ctx, owner, "secret", true); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRoom(ctx, owner, "showcase", false); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"secret", "showcase"} {
		if err := s.SetMember(ctx, owner, room, "carol", auth.RoleEditor); err != nil {
			t.Fatal(err)
		}
		if err := s.SetMember(ctx, owner, room, "dev", auth.RoleViewer); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		room    string
		who     *accounts.User // nil = guest
		want    string
		wantErr error
	}{
		{"open-room", nil, auth.RoleEditor, nil}, // nobody owns it: open to all
		{"open-room", &stranger, auth.RoleEditor, nil},
		{"showcase", &owner, auth.RoleOwner, nil},
		{"showcase", &editor, auth.RoleEditor, nil},
		{"showcase", &viewer, auth.RoleViewer, nil}, // invited as viewer: stays viewer even in a public room
		{"showcase", &stranger, auth.RoleEditor, nil},
		{"showcase", nil, auth.RoleEditor, nil},
		{"secret", &owner, auth.RoleOwner, nil},
		{"secret", &editor, auth.RoleEditor, nil},
		{"secret", &viewer, auth.RoleViewer, nil},
		{"secret", &stranger, "", accounts.ErrForbidden},
		{"secret", nil, "", accounts.ErrForbidden},
	}
	for _, tt := range tests {
		who := "guest"
		if tt.who != nil {
			who = tt.who.Username
		}
		role, err := s.RoleIn(ctx, tt.who, tt.room)
		if role != tt.want || !errors.Is(err, tt.wantErr) {
			t.Errorf("%s in %s: role %q err %v, want %q %v", who, tt.room, role, err, tt.want, tt.wantErr)
		}
	}
}

func TestOnlyTheOwnerManagesMembers(t *testing.T) {
	s := newService()
	owner, _ := s.SignUp(ctx, "owner", "long enough pass")
	carol, _ := s.SignUp(ctx, "carol", "long enough pass")
	s.SignUp(ctx, "dev", "long enough pass")
	s.CreateRoom(ctx, owner, "team", true)
	s.SetMember(ctx, owner, "team", "carol", auth.RoleEditor)

	if err := s.SetMember(ctx, carol, "team", "dev", auth.RoleEditor); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("editor inviting: err = %v, want ErrForbidden", err)
	}
	if err := s.SetMember(ctx, owner, "team", "dev", auth.RoleOwner); !errors.Is(err, accounts.ErrInvalidRole) {
		t.Fatalf("granting owner: err = %v, want ErrInvalidRole", err)
	}
	if err := s.SetMember(ctx, owner, "team", "owner", auth.RoleViewer); !errors.Is(err, accounts.ErrInvalidRole) {
		t.Fatalf("demoting the owner: err = %v, want ErrInvalidRole", err)
	}
	if err := s.SetMember(ctx, owner, "team", "nobody", auth.RoleViewer); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("unknown user: err = %v, want ErrNotFound", err)
	}
	if err := s.RemoveMember(ctx, carol, "team", "carol"); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("editor removing: err = %v, want ErrForbidden", err)
	}

	// Members may see the member list; others may not.
	if list, err := s.Members(ctx, carol, "team"); err != nil || len(list) != 1 {
		t.Fatalf("member listing: %+v %v", list, err)
	}
	stranger := accounts.User{ID: 999, Username: "stranger"}
	if _, err := s.Members(ctx, stranger, "team"); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("stranger listing: err = %v, want ErrForbidden", err)
	}
}

func TestRoomCannotBeCreatedTwice(t *testing.T) {
	s := newService()
	a, _ := s.SignUp(ctx, "asha", "long enough pass")
	b, _ := s.SignUp(ctx, "ben", "long enough pass")
	if err := s.CreateRoom(ctx, a, "mine", true); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRoom(ctx, b, "mine", false); !errors.Is(err, accounts.ErrRoomExists) {
		t.Fatalf("err = %v, want ErrRoomExists", err)
	}
}

func TestGuestName(t *testing.T) {
	if n, err := accounts.GuestName("asha"); err != nil || n != "guest-asha" {
		t.Fatalf("GuestName = %q, %v", n, err)
	}
	for _, bad := range []string{"", "has space", strings.Repeat("a", 27)} {
		if _, err := accounts.GuestName(bad); err == nil {
			t.Errorf("GuestName(%q) should fail", bad)
		}
	}
}

func TestSessionsExpire(t *testing.T) {
	s := newService()
	s.SignUp(ctx, "asha", "long enough pass")
	token, _, _ := s.LogIn(ctx, "asha", "long enough pass")
	if s.SessionTTL() < 24*time.Hour {
		t.Fatalf("session TTL %v seems too short", s.SessionTTL())
	}
	if _, err := s.UserForSession(ctx, token+"x"); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("tampered token: err = %v", err)
	}
}
