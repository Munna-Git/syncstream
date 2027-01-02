package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"

	"github.com/Munna-Git/syncstream/internal/accounts"
)

// PostgreSQL implementation of accounts.Store.

// uniqueViolation is Postgres's error code for a duplicate key.
const uniqueViolation = "23505"

func (p *Postgres) CreateUser(ctx context.Context, username, passwordHash string) (accounts.User, error) {
	u := accounts.User{Username: username}
	err := p.db.QueryRowContext(ctx,
		`INSERT INTO users (username, password_hash) VALUES ($1, $2) RETURNING id`,
		username, passwordHash).Scan(&u.ID)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == uniqueViolation {
		// The unique index on lower(username) decides, not a check before
		// the insert: two sign-ups racing for one name cannot both win.
		return accounts.User{}, accounts.ErrUsernameTaken
	}
	return u, err
}

func (p *Postgres) UserByName(ctx context.Context, username string) (accounts.User, string, error) {
	var (
		u    accounts.User
		hash string
	)
	err := p.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash FROM users WHERE lower(username) = lower($1)`,
		username).Scan(&u.ID, &u.Username, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return accounts.User{}, "", accounts.ErrNotFound
	}
	return u, hash, err
}

func (p *Postgres) CreateSession(ctx context.Context, tokenHash []byte, userID int64, expires time.Time) error {
	_, err := p.db.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`, tokenHash, userID, expires)
	return err
}

func (p *Postgres) SessionUser(ctx context.Context, tokenHash []byte, now time.Time) (accounts.User, error) {
	var u accounts.User
	err := p.db.QueryRowContext(ctx,
		`SELECT u.id, u.username FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = $1 AND s.expires_at > $2`, tokenHash, now).Scan(&u.ID, &u.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return accounts.User{}, accounts.ErrNotFound
	}
	return u, err
}

func (p *Postgres) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// CreateRoom inserts a new room row. If the row already exists (the room was
// created, or someone already used it as an open room), nothing changes and
// ErrRoomExists is returned, so an existing room can never be taken over.
func (p *Postgres) CreateRoom(ctx context.Context, roomID string, ownerID int64, private bool) error {
	res, err := p.db.ExecContext(ctx,
		`INSERT INTO rooms (id, owner_id, private) VALUES ($1, $2, $3) ON CONFLICT (id) DO NOTHING`,
		roomID, ownerID, private)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return accounts.ErrRoomExists
	}
	return nil
}

func (p *Postgres) Room(ctx context.Context, roomID string) (accounts.Room, error) {
	room := accounts.Room{ID: roomID}
	var (
		ownerID   sql.NullInt64
		ownerName sql.NullString
	)
	err := p.db.QueryRowContext(ctx,
		`SELECT r.owner_id, u.username, r.private FROM rooms r LEFT JOIN users u ON u.id = r.owner_id
		 WHERE r.id = $1`, roomID).Scan(&ownerID, &ownerName, &room.Private)
	if errors.Is(err, sql.ErrNoRows) {
		return room, nil // never created or used: Exists stays false
	}
	if err != nil {
		return accounts.Room{}, err
	}
	room.Exists, room.OwnerID, room.OwnerName = true, ownerID.Int64, ownerName.String
	return room, nil
}

func (p *Postgres) SetMember(ctx context.Context, roomID string, userID int64, role string) error {
	_, err := p.db.ExecContext(ctx,
		`INSERT INTO room_members (room_id, user_id, role) VALUES ($1, $2, $3)
		 ON CONFLICT (room_id, user_id) DO UPDATE SET role = EXCLUDED.role`, roomID, userID, role)
	return err
}

func (p *Postgres) RemoveMember(ctx context.Context, roomID string, userID int64) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM room_members WHERE room_id = $1 AND user_id = $2`, roomID, userID)
	return err
}

func (p *Postgres) MemberRole(ctx context.Context, roomID string, userID int64) (string, error) {
	var role string
	err := p.db.QueryRowContext(ctx,
		`SELECT role FROM room_members WHERE room_id = $1 AND user_id = $2`, roomID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", accounts.ErrNotFound
	}
	return role, err
}

func (p *Postgres) Members(ctx context.Context, roomID string) ([]accounts.Member, error) {
	rows, err := p.db.QueryContext(ctx,
		`SELECT u.username, m.role FROM room_members m JOIN users u ON u.id = m.user_id
		 WHERE m.room_id = $1 ORDER BY lower(u.username)`, roomID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []accounts.Member{}
	for rows.Next() {
		var m accounts.Member
		if err := rows.Scan(&m.Username, &m.Role); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

func (p *Postgres) UserRooms(ctx context.Context, userID int64) ([]accounts.RoomSummary, error) {
	rows, err := p.db.QueryContext(ctx,
		`SELECT id, private, 'owner' FROM rooms WHERE owner_id = $1
		 UNION ALL
		 SELECT r.id, r.private, m.role FROM room_members m JOIN rooms r ON r.id = m.room_id WHERE m.user_id = $1
		 ORDER BY 1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []accounts.RoomSummary{}
	for rows.Next() {
		var r accounts.RoomSummary
		if err := rows.Scan(&r.ID, &r.Private, &r.Role); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}
