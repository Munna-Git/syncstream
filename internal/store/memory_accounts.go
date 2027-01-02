package store

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/auth"
)

// In-memory implementation of accounts.Store. Same behaviour as Postgres,
// checked by the same contract tests.

type memUser struct {
	user accounts.User
	hash string
}

type memSession struct {
	userID  int64
	expires time.Time
}

func (m *Memory) CreateUser(ctx context.Context, username, passwordHash string) (accounts.User, error) {
	if err := ctx.Err(); err != nil {
		return accounts.User{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.ToLower(username)
	if _, taken := m.userByName[key]; taken {
		return accounts.User{}, accounts.ErrUsernameTaken
	}
	m.nextUserID++
	u := accounts.User{ID: m.nextUserID, Username: username}
	m.users[u.ID] = &memUser{user: u, hash: passwordHash}
	m.userByName[key] = u.ID
	return u, nil
}

func (m *Memory) UserByName(ctx context.Context, username string) (accounts.User, string, error) {
	if err := ctx.Err(); err != nil {
		return accounts.User{}, "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.userByName[strings.ToLower(username)]
	if !ok {
		return accounts.User{}, "", accounts.ErrNotFound
	}
	u := m.users[id]
	return u.user, u.hash, nil
}

func (m *Memory) CreateSession(ctx context.Context, tokenHash []byte, userID int64, expires time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[string(tokenHash)] = memSession{userID: userID, expires: expires}
	return nil
}

func (m *Memory) SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (accounts.User, error) {
	if err := ctx.Err(); err != nil {
		return accounts.User{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[string(tokenHash)]
	if !ok || !now.Before(s.expires) {
		return accounts.User{}, accounts.ErrNotFound
	}
	return m.users[s.userID].user, nil
}

func (m *Memory) DeleteSession(ctx context.Context, tokenHash []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, string(tokenHash))
	return nil
}

// exists matches Postgres, where a rooms row appears when a room is created
// or first saves something.
func (r *memRoom) exists() bool {
	return r.ownerID != 0 || len(r.ops) > 0 || len(r.snapshots) > 0
}

func (m *Memory) CreateRoom(ctx context.Context, roomID string, ownerID int64, private bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(roomID)
	if r.exists() {
		return accounts.ErrRoomExists
	}
	r.ownerID, r.private = ownerID, private
	return nil
}

func (m *Memory) Room(ctx context.Context, roomID string) (accounts.Room, error) {
	if err := ctx.Err(); err != nil {
		return accounts.Room{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.room(roomID)
	room := accounts.Room{ID: roomID, Exists: r.exists(), OwnerID: r.ownerID, Private: r.private}
	if u, ok := m.users[r.ownerID]; ok {
		room.OwnerName = u.user.Username
	}
	return room, nil
}

func (m *Memory) SetMember(ctx context.Context, roomID string, userID int64, role string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.room(roomID).members[userID] = role
	return nil
}

func (m *Memory) RemoveMember(ctx context.Context, roomID string, userID int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.room(roomID).members, userID)
	return nil
}

func (m *Memory) MemberRole(ctx context.Context, roomID string, userID int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	role, ok := m.room(roomID).members[userID]
	if !ok {
		return "", accounts.ErrNotFound
	}
	return role, nil
}

func (m *Memory) Members(ctx context.Context, roomID string) ([]accounts.Member, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	list := []accounts.Member{}
	for id, role := range m.room(roomID).members {
		list = append(list, accounts.Member{Username: m.users[id].user.Username, Role: role})
	}
	sort.Slice(list, func(i, j int) bool { return strings.ToLower(list[i].Username) < strings.ToLower(list[j].Username) })
	return list, nil
}

func (m *Memory) UserRooms(ctx context.Context, userID int64) ([]accounts.RoomSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	list := []accounts.RoomSummary{}
	for id, r := range m.rooms {
		switch role, member := r.members[userID]; {
		case r.ownerID == userID:
			list = append(list, accounts.RoomSummary{ID: id, Private: r.private, Role: auth.RoleOwner})
		case member:
			list = append(list, accounts.RoomSummary{ID: id, Private: r.private, Role: role})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list, nil
}
