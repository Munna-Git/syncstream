// Package accounts holds users, sessions and room permissions: who may join
// a room, and with which role.
//
// Like board, it knows nothing about HTTP or SQL. The gateway calls the
// Service; storage implements the Store interface below.
//
// The permission rules in one place:
//
//	room nobody owns (never created) -> anyone, guests included, may edit
//	public room with an owner        -> owner: owner; members: their role; anyone else: editor
//	private room                     -> owner and invited members only; guests never
//
// Roles: owner (can edit and manage members), editor (can edit), viewer
// (sees everything live, cannot edit).
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Munna-Git/syncstream/internal/auth"
)

// Errors the Service returns. The gateway maps each to an HTTP status.
var (
	ErrInvalidUsername = errors.New("username must be 1-32 letters, digits, - or _, and not start with guest-")
	ErrWeakPassword    = errors.New("password must be 8-128 characters")
	ErrUsernameTaken   = errors.New("username is taken")
	ErrBadCredentials  = errors.New("wrong username or password")
	ErrNotFound        = errors.New("not found")
	ErrForbidden       = errors.New("not allowed")
	ErrRoomExists      = errors.New("room already exists")
	ErrInvalidRole     = errors.New("role must be editor or viewer")
)

// GuestPrefix starts every guest's name. Accounts cannot use it, so a guest
// can never pass as a registered user.
const GuestPrefix = "guest-"

// User is a registered account.
type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// Room is what permissions need to know about a room.
type Room struct {
	ID        string
	Exists    bool  // false if nobody has created or used it yet
	OwnerID   int64 // 0 if nobody owns it
	OwnerName string
	Private   bool
}

// Member is a user invited to a room, with their role.
type Member struct {
	Username string `json:"username"`
	Role     string `json:"role"`
}

// RoomSummary is one entry in a user's list of rooms.
type RoomSummary struct {
	ID      string `json:"id"`
	Private bool   `json:"private"`
	Role    string `json:"role"`
}

// Store is the storage the Service needs. store.Memory and store.Postgres
// implement it; the contract tests in package store check both.
type Store interface {
	CreateUser(ctx context.Context, username, passwordHash string) (User, error) // ErrUsernameTaken (case-insensitive)
	UserByName(ctx context.Context, username string) (User, string, error)       // case-insensitive; ErrNotFound
	CreateSession(ctx context.Context, tokenHash []byte, userID int64, expires time.Time) error
	SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (User, error) // ErrNotFound if missing or expired
	DeleteSession(ctx context.Context, tokenHash []byte) error

	CreateRoom(ctx context.Context, roomID string, ownerID int64, private bool) error // ErrRoomExists
	Room(ctx context.Context, roomID string) (Room, error)
	SetMember(ctx context.Context, roomID string, userID int64, role string) error
	RemoveMember(ctx context.Context, roomID string, userID int64) error
	MemberRole(ctx context.Context, roomID string, userID int64) (string, error) // ErrNotFound
	Members(ctx context.Context, roomID string) ([]Member, error)
	UserRooms(ctx context.Context, userID int64) ([]RoomSummary, error)
}

// Service implements sign-up, login, sessions and permissions.
type Service struct {
	store      Store
	iterations int
	sessionTTL time.Duration
	now        func() time.Time
	dummyHash  string // checked when a username does not exist, so timing does not reveal that
}

// NewService returns a Service. iterations is the password hashing cost
// (DefaultIterations in production; tests use a small number to stay fast).
func NewService(store Store, iterations int) *Service {
	dummy, _ := HashPassword("not-a-real-password", iterations)
	return &Service{store: store, iterations: iterations, sessionTTL: 30 * 24 * time.Hour, now: time.Now, dummyHash: dummy}
}

// SessionTTL is how long a login lasts.
func (s *Service) SessionTTL() time.Duration { return s.sessionTTL }

func validUsername(name string) bool {
	return auth.ValidUser(name) && !strings.HasPrefix(strings.ToLower(name), GuestPrefix)
}

// SignUp creates an account.
func (s *Service) SignUp(ctx context.Context, username, password string) (User, error) {
	if !validUsername(username) {
		return User{}, ErrInvalidUsername
	}
	if n := utf8.RuneCountInString(password); n < 8 || n > 128 {
		return User{}, ErrWeakPassword
	}
	hash, err := HashPassword(password, s.iterations)
	if err != nil {
		return User{}, err
	}
	return s.store.CreateUser(ctx, username, hash)
}

// LogIn checks a password and starts a session. It returns the session
// token for the cookie; only a hash of it is stored.
func (s *Service) LogIn(ctx context.Context, username, password string) (string, User, error) {
	u, hash, err := s.store.UserByName(ctx, username)
	if errors.Is(err, ErrNotFound) {
		CheckPassword(password, s.dummyHash) // same work as a real check
		return "", User{}, ErrBadCredentials // same error as a wrong password
	}
	if err != nil {
		return "", User{}, err
	}
	if !CheckPassword(password, hash) {
		return "", User{}, ErrBadCredentials
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", User{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	if err := s.store.CreateSession(ctx, hashToken(token), u.ID, s.now().Add(s.sessionTTL)); err != nil {
		return "", User{}, err
	}
	return token, u, nil
}

// UserForSession returns the user a session token belongs to.
func (s *Service) UserForSession(ctx context.Context, token string) (User, error) {
	if token == "" {
		return User{}, ErrNotFound
	}
	return s.store.SessionUser(ctx, hashToken(token), s.now())
}

// LogOut ends a session. Because sessions live in the database, logging out
// really ends them, even if someone copied the cookie.
func (s *Service) LogOut(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	return s.store.DeleteSession(ctx, hashToken(token))
}

// hashToken is what the database stores instead of the session token, so a
// leaked database does not contain usable sessions.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// CreateRoom creates a room owned by user. Only a room nobody has used yet
// can be created, so nobody can take over an existing public room.
func (s *Service) CreateRoom(ctx context.Context, user User, roomID string, private bool) error {
	if !auth.ValidRoom(roomID) {
		return ErrNotFound
	}
	return s.store.CreateRoom(ctx, roomID, user.ID, private)
}

// RoleIn returns the role user (nil for a guest) has in a room, or
// ErrForbidden. See the package comment for the rules.
func (s *Service) RoleIn(ctx context.Context, user *User, roomID string) (string, error) {
	room, err := s.store.Room(ctx, roomID)
	if err != nil {
		return "", err
	}
	if !room.Exists || room.OwnerID == 0 {
		return auth.RoleEditor, nil
	}
	if user != nil {
		if user.ID == room.OwnerID {
			return auth.RoleOwner, nil
		}
		role, err := s.store.MemberRole(ctx, roomID, user.ID)
		if err == nil {
			return role, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	if room.Private {
		return "", ErrForbidden
	}
	return auth.RoleEditor, nil
}

// RoomInfo returns a room and the caller's role in it.
func (s *Service) RoomInfo(ctx context.Context, user *User, roomID string) (Room, string, error) {
	role, err := s.RoleIn(ctx, user, roomID)
	if err != nil {
		return Room{}, "", err
	}
	room, err := s.store.Room(ctx, roomID)
	return room, role, err
}

// ownedRoom returns the room if actor owns it.
func (s *Service) ownedRoom(ctx context.Context, actor User, roomID string) (Room, error) {
	room, err := s.store.Room(ctx, roomID)
	if err != nil {
		return Room{}, err
	}
	if !room.Exists || room.OwnerID != actor.ID {
		return Room{}, ErrForbidden
	}
	return room, nil
}

// SetMember invites username to a room with role, or changes their role.
// Only the owner may do this. The change applies from the member's next
// connection (tokens carry the role and last one minute).
func (s *Service) SetMember(ctx context.Context, actor User, roomID, username, role string) error {
	if role != auth.RoleEditor && role != auth.RoleViewer {
		return ErrInvalidRole
	}
	room, err := s.ownedRoom(ctx, actor, roomID)
	if err != nil {
		return err
	}
	target, _, err := s.store.UserByName(ctx, username)
	if err != nil {
		return err
	}
	if target.ID == room.OwnerID {
		return ErrInvalidRole // the owner is always the owner
	}
	return s.store.SetMember(ctx, roomID, target.ID, role)
}

// RemoveMember takes username out of a room. Only the owner may do this.
func (s *Service) RemoveMember(ctx context.Context, actor User, roomID, username string) error {
	if _, err := s.ownedRoom(ctx, actor, roomID); err != nil {
		return err
	}
	target, _, err := s.store.UserByName(ctx, username)
	if err != nil {
		return err
	}
	return s.store.RemoveMember(ctx, roomID, target.ID)
}

// Members lists a room's invited members. The owner and members may see it.
func (s *Service) Members(ctx context.Context, actor User, roomID string) ([]Member, error) {
	room, err := s.store.Room(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room.OwnerID != actor.ID {
		if _, err := s.store.MemberRole(ctx, roomID, actor.ID); err != nil {
			return nil, ErrForbidden
		}
	}
	return s.store.Members(ctx, roomID)
}

// Rooms lists the rooms a user owns or was invited to.
func (s *Service) Rooms(ctx context.Context, user User) ([]RoomSummary, error) {
	return s.store.UserRooms(ctx, user.ID)
}

// GuestName turns a display name into a guest user name, such as guest-asha.
func GuestName(display string) (string, error) {
	name := GuestPrefix + display
	if display == "" || !auth.ValidUser(name) {
		return "", ErrInvalidUsername
	}
	return name, nil
}
