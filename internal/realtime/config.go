// Package realtime is the live part of SyncStream: WebSocket connections, rooms,
// presence, and background saving.
//
// The concurrency model in one paragraph:
//   - Each connection has two goroutines: readPump reads from the socket,
//     writePump writes to it. A slow write never blocks reading.
//   - Each room is one goroutine that owns all of the room's data (the board,
//     the member list, cursors). Nothing else touches that data, so it needs
//     no locks. Other goroutines talk to the room only through channels.
//   - Each room also has a persister goroutine that writes to the database,
//     so a slow database never slows down live messages, and keeps the room's
//     lease (ownership across server instances) alive.
//
// See learn/03-concurrency-model.md for the full walk-through.
package realtime

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"time"
)

// Config tunes rooms and connections. Zero fields get the defaults below.
type Config struct {
	MaxRoomMembers int // connections allowed in one room
	SendBuffer     int // reliable messages queued per client before it is "too slow"
	HistorySize    int // recent ops kept in memory for reconnecting clients

	PresenceInterval time.Duration // how often cursor positions are broadcast
	FlushInterval    time.Duration // how often unsaved ops are handed to the persister
	FlushBatch       int           // hand ops over early once this many are waiting
	SnapshotEvery    int           // take a snapshot after this many ops...
	SnapshotInterval time.Duration // ...or after this long, if anything changed
	MaxPendingOps    int           // unsaved ops kept while storage is slow before switching to a snapshot
	IdleTimeout      time.Duration // how long an empty room stays in memory

	PingInterval time.Duration // how often the server pings each client
	PongTimeout  time.Duration // a client silent for this long is treated as gone
	WriteTimeout time.Duration // a single socket write may take at most this long
	HelloTimeout time.Duration // a new connection must send hello within this time

	RateLimit float64 // messages per second a client may send on average
	RateBurst float64 // messages a client may send in a short burst

	LoadTimeout  time.Duration // limit for loading a room from storage
	FlushTimeout time.Duration // limit for the final save when a room closes

	InstanceID string        // unique name of this server process, used as the lease owner
	LeaseTTL   time.Duration // how long a room lease lasts without renewal; renewed every LeaseTTL/3
}

func (c Config) withDefaults() Config {
	setInt := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	setDur := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	setFloat := func(v *float64, d float64) {
		if *v <= 0 {
			*v = d
		}
	}
	setInt(&c.MaxRoomMembers, 50)
	setInt(&c.SendBuffer, 256)
	setInt(&c.HistorySize, 1000)
	setDur(&c.PresenceInterval, 50*time.Millisecond)
	setDur(&c.FlushInterval, time.Second)
	setInt(&c.FlushBatch, 100)
	setInt(&c.SnapshotEvery, 200)
	setDur(&c.SnapshotInterval, 30*time.Second)
	setInt(&c.MaxPendingOps, 10000)
	setDur(&c.IdleTimeout, 30*time.Second)
	setDur(&c.PingInterval, 30*time.Second)
	setDur(&c.PongTimeout, 60*time.Second)
	setDur(&c.WriteTimeout, 10*time.Second)
	setDur(&c.HelloTimeout, 10*time.Second)
	setFloat(&c.RateLimit, 50)
	setFloat(&c.RateBurst, 100)
	setDur(&c.LoadTimeout, 5*time.Second)
	setDur(&c.FlushTimeout, 5*time.Second)
	setDur(&c.LeaseTTL, 15*time.Second)
	if c.InstanceID == "" {
		c.InstanceID = defaultInstanceID()
	}
	return c
}

// defaultInstanceID is the hostname plus a random suffix. The suffix keeps
// it unique even if a restarted process reuses the hostname, so the new
// process never mistakes the old one's leases for its own.
func defaultInstanceID() string {
	host, err := os.Hostname()
	if err != nil {
		host = "syncstream"
	}
	b := make([]byte, 4)
	rand.Read(b)
	return host + "-" + hex.EncodeToString(b)
}
