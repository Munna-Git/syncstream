package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"time"

	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/lease"
	"github.com/Munna-Git/syncstream/internal/metrics"
	"github.com/Munna-Git/syncstream/internal/protocol"
)

// Room is one shared board and the clients connected to it.
//
// Only the room's own goroutine (run) reads or writes the fields under
// "owned by run". Everyone else sends it a request on a channel. Because
// requests are handled one at a time, ops are applied in exactly one order,
// and that order is the sequence numbers.
type Room struct {
	id    string
	hub   *Hub
	cfg   Config
	store Store
	log   *slog.Logger

	joinCh  chan joinReq
	leaveCh chan *Client
	inbox   chan inbound
	stopCh  chan struct{}
	done    chan struct{} // closed when run returns
	loadErr error         // set before done is closed

	// Owned by run.
	board         *board.Board
	members       map[string]*Client         // by session ID
	cursors       map[string]*protocol.Point // by session ID
	presenceDirty bool
	hist          *history
	lease         lease.Lease
	persister     *persister
	pending       []board.SeqOp // accepted but not yet handed to the persister
	needSnapshot  bool
	sinceSnapshot int  // ops applied since the last snapshot was queued
	dirty         bool // anything changed since the last snapshot was queued
	idle          *time.Timer
	idleC         <-chan time.Time // nil (blocks forever) while the room has members
}

type joinReq struct {
	c       *Client
	lastSeq uint64
	reply   chan error // buffered, so the room never blocks replying
}

type inbound struct {
	c   *Client
	msg protocol.Inbound
	at  time.Time // when the room was handed the message, for the latency metric
}

var errRoomGone = errors.New("room closed")

func newRoom(id string, h *Hub) *Room {
	return &Room{
		id:      id,
		hub:     h,
		cfg:     h.cfg,
		store:   h.store,
		log:     h.log.With("room", id),
		joinCh:  make(chan joinReq),
		leaveCh: make(chan *Client),
		inbox:   make(chan inbound, 256),
		stopCh:  make(chan struct{}),
		done:    make(chan struct{}),
		members: make(map[string]*Client),
		cursors: make(map[string]*protocol.Point),
		hist:    newHistory(h.cfg.HistorySize),
	}
}

// ---- Called from other goroutines -------------------------------------------

// join asks the room to add c. It returns errRoomGone if the room shut down
// first; the hub then retries with a fresh room.
func (r *Room) join(ctx context.Context, c *Client, lastSeq uint64) error {
	req := joinReq{c: c, lastSeq: lastSeq, reply: make(chan error, 1)}
	select {
	case r.joinCh <- req:
		return <-req.reply // the room always replies once it has taken the request
	case <-r.done:
		return errRoomGone
	case <-ctx.Done():
		return ctx.Err()
	}
}

// submit passes a client message to the room. If the inbox is full this
// blocks, which slows that client's reads, which in turn makes TCP slow the
// sender down: backpressure on the way in is simply waiting.
func (r *Room) submit(c *Client, msg protocol.Inbound) bool {
	select {
	case r.inbox <- inbound{c: c, msg: msg, at: time.Now()}:
		return true
	case <-r.done:
		return false
	}
}

func (r *Room) leave(c *Client) {
	select {
	case r.leaveCh <- c:
	case <-r.done:
	}
}

func (r *Room) stop() {
	select {
	case r.stopCh <- struct{}{}:
	case <-r.done:
	}
}

// ---- The room goroutine -------------------------------------------------------

func (r *Room) run() {
	defer close(r.done)
	if err := r.load(); err != nil {
		if errors.Is(err, ErrRoomElsewhere) {
			r.log.Info("room is owned by another instance; asked it to hand over")
		} else {
			r.log.Error("load failed", "err", err)
		}
		r.loadErr = err
		r.hub.detach(r)
		return
	}
	r.persister = startPersister(r.lease, r.cfg.LeaseTTL, r.store, r.log)

	presenceTick := time.NewTicker(r.cfg.PresenceInterval)
	flushTick := time.NewTicker(r.cfg.FlushInterval)
	snapshotTick := time.NewTicker(r.cfg.SnapshotInterval)
	defer presenceTick.Stop()
	defer flushTick.Stop()
	defer snapshotTick.Stop()
	r.idle = time.NewTimer(r.cfg.IdleTimeout) // a new room is empty until its first join arrives
	r.idleC = r.idle.C

	for {
		select {
		case req := <-r.joinCh:
			req.reply <- r.handleJoin(req.c, req.lastSeq)
		case c := <-r.leaveCh:
			if r.members[c.session] == c {
				r.remove(c, protocol.CloseNormal, "")
			}
		case in := <-r.inbox:
			r.handleInbound(in)
		case <-presenceTick.C:
			r.flushPresence()
		case <-flushTick.C:
			r.flush()
		case <-snapshotTick.C:
			if r.dirty {
				r.needSnapshot = true
				r.flush()
			}
		case <-r.idleC:
			// Still empty after IdleTimeout: save everything, then leave the
			// hub. Saving first matters: the next client to ask for this room
			// gets a new Room that loads from storage, so storage must be
			// complete before anyone can create that new Room.
			r.close(false)
			return
		case <-r.stopCh:
			r.close(true)
			return
		case <-r.persister.handover:
			// Another instance asked for this room, usually because the
			// proxy now routes the room there (an instance was added or came
			// back). Close it like a restart: clients reconnect and land on
			// the other instance, which loads what we just saved.
			metrics.Handovers.Inc()
			r.log.Info("handing the room over to another instance")
			r.close(true)
			return
		case <-r.persister.lost:
			// Another instance took the room (our lease expired, for example
			// during a network problem). Our writes are now refused, so stop
			// at once and send clients to the real owner.
			r.close(true)
			return
		}
	}
}

// load takes the room's lease, then rebuilds the board from the newest
// snapshot plus the ops after it. The lease comes first: loading data that
// another instance is still changing would give a stale board.
func (r *Room) load() error {
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.LoadTimeout)
	defer cancel()
	l, err := r.store.AcquireLease(ctx, r.id, r.cfg.InstanceID, r.cfg.LeaseTTL)
	if errors.Is(err, lease.ErrHeld) {
		metrics.LeasesRefused.Inc()
		return ErrRoomElsewhere
	}
	if err != nil {
		return fmt.Errorf("acquire lease: %w", err)
	}
	metrics.LeasesAcquired.Inc()
	r.lease = l

	b, tail, err := r.store.LoadRoom(ctx, r.id)
	if err != nil {
		r.store.ReleaseLease(context.Background(), l)
		return err
	}
	applied, err := b.ApplyAll(tail)
	if err != nil {
		// A gap in the saved log (possible after storage was down and ops
		// were dropped in favour of a snapshot). Keep what applies cleanly.
		r.log.Warn("stopped replaying saved ops at a gap", "applied", applied, "err", err)
	}
	for _, so := range tail[:applied] {
		r.hist.add(so)
	}
	r.board = b
	r.log.Info("room loaded", "seq", b.Seq, "notes", len(b.Notes), "epoch", l.Epoch)
	return nil
}

func (r *Room) handleJoin(c *Client, lastSeq uint64) error {
	old, reconnecting := r.members[c.session]
	if reconnecting && old.user != c.user {
		return ErrSessionTaken // someone else's session ID: refuse rather than kick them
	}
	if !reconnecting && len(r.members) >= r.cfg.MaxRoomMembers {
		return ErrRoomFull
	}
	if reconnecting {
		// The same page connected again, so the old connection is a ghost
		// (its network died but its heartbeat timeout has not fired yet).
		// Swap it out quietly: others never saw the page leave.
		old.q.close(protocol.CloseReplaced, "replaced by a newer connection", false)
	}
	r.members[c.session] = c
	r.idle.Stop()
	r.idleC = nil

	// Catch the client up: just the missed ops if we still have them,
	// otherwise the whole board.
	if ops, ok := r.hist.since(lastSeq, r.board.Seq); ok && lastSeq > 0 {
		r.sendTo(c, protocol.Replay(c.member(), r.board.Seq, ops, r.memberList()))
	} else {
		r.sendTo(c, protocol.Welcome(c.member(), r.board, r.memberList()))
	}
	if !reconnecting {
		r.broadcastExcept(c, protocol.UserJoined(c.member()))
	}
	return nil
}

func (r *Room) handleInbound(in inbound) {
	c, msg := in.c, in.msg
	if r.members[c.session] != c {
		return // from a connection that was replaced or removed; ignore
	}
	switch msg.Type {
	case protocol.TypeCursor:
		r.cursors[c.session] = &protocol.Point{X: msg.X, Y: msg.Y}
		r.presenceDirty = true
	case protocol.TypeOp:
		r.applyOp(c, msg.ClientSeq, *msg.Op, in.at)
	}
}

// applyOp is the heart of the system: validate against the board, give the
// op the next sequence number, broadcast it, and queue it for saving.
func (r *Room) applyOp(c *Client, clientSeq uint64, op board.Op, receivedAt time.Time) {
	if c.role == auth.RoleViewer {
		// The token decided the role; the room enforces it. A viewer's page
		// hides the editing controls, but the server never trusts the page.
		metrics.OpsRejected.Inc()
		r.sendTo(c, protocol.OpRejected(clientSeq, "forbidden"))
		return
	}
	next := r.board.Seq + 1
	if err := r.board.Apply(next, op); err != nil {
		metrics.OpsRejected.Inc()
		r.sendTo(c, protocol.OpRejected(clientSeq, rejectReason(err)))
		return
	}
	metrics.OpsApplied.Inc()
	so := board.SeqOp{Seq: next, User: c.user, From: c.session, ClientSeq: clientSeq, Op: op}
	r.hist.add(so)
	r.pending = append(r.pending, so)
	r.sinceSnapshot++
	r.dirty = true

	// Encode once, send the same bytes to everyone. With 50 members this is
	// one json.Marshal instead of 50.
	r.broadcast(protocol.Op(so))
	metrics.OpLatency.Observe(time.Since(receivedAt))

	if r.sinceSnapshot >= r.cfg.SnapshotEvery {
		r.needSnapshot = true
	}
	if r.needSnapshot || len(r.pending) >= r.cfg.FlushBatch {
		r.flush()
	}
}

func rejectReason(err error) string {
	switch {
	case errors.Is(err, board.ErrNotFound):
		return "not_found"
	case errors.Is(err, board.ErrExists):
		return "exists"
	case errors.Is(err, board.ErrFull):
		return "board_full"
	default:
		return "invalid"
	}
}

// ---- Sending ------------------------------------------------------------------

// broadcast queues msg for every member. A member whose queue is full is
// too slow: it is disconnected, and nobody else waits for it.
func (r *Room) broadcast(msg []byte) { r.broadcastExcept(nil, msg) }

func (r *Room) broadcastExcept(skip *Client, msg []byte) {
	var slow []*Client
	for _, c := range r.members {
		if c == skip {
			continue
		}
		if c.q.push(msg) {
			metrics.MessagesQueued.Inc()
		} else {
			slow = append(slow, c)
		}
	}
	// Remove slow clients after the loop. remove broadcasts user_left, which
	// may find more slow clients; that recursion ends because each call
	// removes at least one member.
	for _, c := range slow {
		metrics.SlowClientKicks.Inc()
		r.remove(c, protocol.CloseTooSlow, "could not keep up")
	}
}

func (r *Room) sendTo(c *Client, msg []byte) {
	if c.q.push(msg) {
		metrics.MessagesQueued.Inc()
		return
	}
	metrics.SlowClientKicks.Inc()
	r.remove(c, protocol.CloseTooSlow, "could not keep up")
}

// remove takes c out of the room, closes its connection with code, and tells
// everyone else.
func (r *Room) remove(c *Client, code int, reason string) {
	if r.members[c.session] != c {
		return
	}
	delete(r.members, c.session)
	if _, had := r.cursors[c.session]; had {
		delete(r.cursors, c.session)
		r.presenceDirty = true
	}
	c.q.close(code, reason, false)
	r.broadcast(protocol.UserLeft(c.member()))
	if len(r.members) == 0 {
		r.idle.Reset(r.cfg.IdleTimeout)
		r.idleC = r.idle.C
	}
}

// flushPresence sends everyone's latest cursor, at most once per
// PresenceInterval. Ten cursor moves in 50ms become one message.
func (r *Room) flushPresence() {
	if !r.presenceDirty {
		return
	}
	r.presenceDirty = false
	msg := protocol.Presence(r.memberList())
	for _, c := range r.members {
		if c.q.setEphemeral(msg) {
			metrics.PresenceCoalesced.Inc()
		}
	}
}

// memberList returns members sorted by session, so every client sees the
// same order.
func (r *Room) memberList() []protocol.Member {
	list := make([]protocol.Member, 0, len(r.members))
	for _, c := range r.members {
		m := c.member()
		m.Cursor = r.cursors[c.session]
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Session < list[j].Session })
	return list
}

// ---- Saving -------------------------------------------------------------------

// flush hands pending ops (and a snapshot, if one is due) to the persister.
// It never blocks: if the persister is busy, the ops stay pending.
func (r *Room) flush() {
	job, ok := r.nextJob()
	if !ok {
		return
	}
	if r.persister.trySubmit(job) {
		r.jobSubmitted(job)
		return
	}
	// Storage is behind. Pending ops would grow without limit if it stays
	// down, so past MaxPendingOps we drop them and save a snapshot instead:
	// one snapshot at the current seq contains everything those ops did.
	if len(r.pending) > r.cfg.MaxPendingOps {
		metrics.PendingDropped.Add(int64(len(r.pending)))
		r.log.Warn("storage is behind; replacing pending ops with a snapshot", "dropped", len(r.pending))
		r.pending = nil
		r.needSnapshot = true
	}
}

func (r *Room) nextJob() (persistJob, bool) {
	if len(r.pending) == 0 && !r.needSnapshot {
		return persistJob{}, false
	}
	job := persistJob{ops: r.pending}
	if r.needSnapshot {
		data, err := json.Marshal(r.board)
		if err != nil {
			panic(fmt.Sprintf("encode board: %v", err)) // only strings and finite numbers inside
		}
		job.snapshot, job.snapSeq = data, r.board.Seq
	}
	return job, true
}

func (r *Room) jobSubmitted(job persistJob) {
	r.pending = nil // the persister owns the old slice now; start a new one
	if job.snapshot != nil {
		r.needSnapshot = false
		r.sinceSnapshot = 0
		r.dirty = false
	}
}

// close shuts the room down: tell clients (on restart), save everything,
// disconnect everyone, and leave the hub.
func (r *Room) close(restart bool) {
	if restart {
		// Each client gets a different random delay, so thousands of pages
		// do not all reconnect in the same millisecond (a "thundering herd").
		for _, c := range r.members {
			r.sendTo(c, protocol.Reconnect(500+rand.IntN(2500)))
		}
	}

	if r.dirty {
		r.needSnapshot = true
	}
	job, _ := r.nextJob() // may be empty; finish still waits for earlier jobs
	if err := r.persister.finish(job, r.cfg.FlushTimeout); err != nil {
		r.log.Error("final save incomplete", "err", err)
	}

	code, reason := protocol.CloseNormal, ""
	if restart {
		code, reason = protocol.CloseServerRestart, "server restarting"
	}
	for _, c := range r.members {
		c.q.close(code, reason, restart) // on restart, deliver the reconnect message first
	}
	r.hub.detach(r)
	r.log.Info("room closed", "seq", r.board.Seq, "restart", restart)
}
