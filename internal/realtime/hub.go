package realtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/Munna-Git/syncstream/internal/metrics"
)

// Errors returned by Hub.Join.
var (
	ErrRoomFull     = errors.New("room is full")
	ErrShuttingDown = errors.New("server is shutting down")
	ErrSessionTaken = errors.New("session ID belongs to another user")
	// ErrRoomElsewhere means another server instance runs this room. It has
	// been asked to hand the room over, so retrying shortly will succeed.
	ErrRoomElsewhere = errors.New("room is running on another server instance")
)

// Hub finds or creates rooms. It is the only place with a mutex, and that
// mutex only guards the rooms map, never room contents.
type Hub struct {
	cfg   Config
	store Store
	log   *slog.Logger

	mu      sync.Mutex
	rooms   map[string]*Room
	closing bool
	running sync.WaitGroup // one per room goroutine
}

// NewHub returns a hub whose rooms save to store.
func NewHub(cfg Config, store Store, log *slog.Logger) *Hub {
	return &Hub{
		cfg:   cfg.withDefaults(),
		store: store,
		log:   log,
		rooms: make(map[string]*Room),
	}
}

// Join adds c to the room, creating and loading the room if needed.
func (h *Hub) Join(ctx context.Context, roomID string, c *Client, lastSeq uint64) (*Room, error) {
	// A room can be closing at the moment we find it (it went idle). Then
	// join returns errRoomGone and we try again; by then the hub has
	// forgotten the old room and creates a fresh one.
	for range 3 {
		r, err := h.getOrCreate(roomID)
		if err != nil {
			return nil, err
		}
		err = r.join(ctx, c, lastSeq)
		if errors.Is(err, errRoomGone) {
			if r.loadErr != nil {
				return nil, r.loadErr
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	return nil, errRoomGone
}

func (h *Hub) getOrCreate(roomID string) (*Room, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return nil, ErrShuttingDown
	}
	if r, ok := h.rooms[roomID]; ok {
		return r, nil
	}
	r := newRoom(roomID, h)
	h.rooms[roomID] = r
	metrics.RoomsActive.Inc()
	h.running.Add(1)
	go func() {
		defer h.running.Done()
		r.run()
	}()
	return r, nil
}

// detach is called by a room's own goroutine as it shuts down.
func (h *Hub) detach(r *Room) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rooms[r.id] == r {
		delete(h.rooms, r.id)
		metrics.RoomsActive.Dec()
	}
}

// InstanceID is the name this server uses as the owner of room leases.
func (h *Hub) InstanceID() string { return h.cfg.InstanceID }

// Closing reports whether Shutdown has started.
func (h *Hub) Closing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closing
}

// Shutdown stops accepting joins, then closes every room: each one tells its
// clients to reconnect, saves its state, and disconnects them. It returns
// when all rooms are done or ctx expires.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	rooms := make([]*Room, 0, len(h.rooms))
	for _, r := range h.rooms {
		rooms = append(rooms, r)
	}
	h.mu.Unlock()

	for _, r := range rooms {
		go r.stop() // rooms save in parallel
	}
	done := make(chan struct{})
	go func() {
		h.running.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// roomCount is used by tests.
func (h *Hub) roomCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms)
}
