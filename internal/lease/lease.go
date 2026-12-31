// Package lease defines room ownership between server instances.
//
// When several SyncStream servers share one database, each room must be run
// by exactly one of them at a time. Otherwise two servers would hand out the
// same sequence numbers to different ops ("split brain") and the board would
// fork.
//
// A lease is a row in the database that says "instance O owns room R until
// time T". The owner renews it every few seconds. If the owner dies, the
// lease expires and another instance may take the room.
//
// Expiry alone is not enough: a paused or partitioned owner may not know it
// lost the lease and keep writing. So every lease carries an epoch, a number
// that goes up each time the room changes hands, and every write checks it.
// A write with an old epoch is refused. This is called fencing, and the
// epoch is the fencing token.
//
// This package only holds the shared types; the store implements leases and
// realtime uses them. Both import this package, and neither imports the other.
package lease

import "errors"

// Lease is proof that Owner held Room at Epoch.
type Lease struct {
	Room  string
	Owner string // a unique ID per server process
	Epoch uint64 // increases every time the room changes owner
}

var (
	// ErrHeld means another instance owns the room right now.
	ErrHeld = errors.New("lease: room is owned by another instance")
	// ErrLost means this lease is no longer valid: another instance took
	// the room over. The holder must stop writing and close the room.
	ErrLost = errors.New("lease: lost to another instance")
)
