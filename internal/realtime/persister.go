package realtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/lease"
	"github.com/Munna-Git/syncstream/internal/metrics"
)

// persistJob is one unit of work for the persister: ops to append, then
// optionally a snapshot. The persister handles jobs strictly in order.
type persistJob struct {
	ops      []board.SeqOp
	snapshot []byte // board JSON, or nil
	snapSeq  uint64
}

// persister writes one room's ops and snapshots to storage in the
// background, so the room goroutine never waits on the database. It also
// keeps the room's lease alive, and tells the room if the lease is lost or
// another instance asks for the room.
type persister struct {
	lease lease.Lease
	ttl   time.Duration
	store Store
	log   *slog.Logger

	jobs   chan persistJob
	done   chan struct{}
	ctx    context.Context // cancelled to make retries give up
	cancel context.CancelFunc

	// Signals to the room. Each is closed at most once.
	lost         chan struct{} // the lease was taken over: stop writing, close the room
	handover     chan struct{} // another instance asked for the room: hand it over
	lostOnce     sync.Once
	handoverOnce sync.Once
	isLost       bool // only read and written by run
}

var errFlushTimeout = errors.New("final save did not finish in time")

func startPersister(l lease.Lease, ttl time.Duration, store Store, log *slog.Logger) *persister {
	ctx, cancel := context.WithCancel(context.Background())
	p := &persister{
		lease:    l,
		ttl:      ttl,
		store:    store,
		log:      log,
		jobs:     make(chan persistJob, 64),
		done:     make(chan struct{}),
		ctx:      ctx,
		cancel:   cancel,
		lost:     make(chan struct{}),
		handover: make(chan struct{}),
	}
	go p.run()
	return p
}

// trySubmit hands over a job without blocking. False means the persister is
// still busy with earlier jobs (storage is slow); the room keeps the ops and
// tries again later.
func (p *persister) trySubmit(j persistJob) bool {
	select {
	case p.jobs <- j:
		return true
	default:
		return false
	}
}

// finish submits the last job, waits for every queued job to be written,
// releases the lease (unless it was lost), and stops the persister. It gives
// up after timeout.
func (p *persister) finish(j persistJob, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case p.jobs <- j:
	case <-timer.C:
		p.cancel()
		close(p.jobs)
		<-p.done
		return errFlushTimeout
	}
	close(p.jobs) // run() exits after writing what is left
	select {
	case <-p.done:
		return nil
	case <-timer.C:
		p.cancel() // stop retrying; run() then drains quickly and exits
		<-p.done
		return errFlushTimeout
	}
}

func (p *persister) run() {
	defer close(p.done)
	renew := time.NewTicker(p.ttl / 3)
	defer renew.Stop()

	for {
		select {
		case j, ok := <-p.jobs:
			if !ok {
				p.release()
				return
			}
			p.write(j)
		case <-renew.C:
			p.renew()
		}
	}
}

func (p *persister) write(j persistJob) {
	if p.isLost {
		return // another instance owns the room now; our writes would be refused
	}
	if len(j.ops) > 0 {
		ops := j.ops
		if p.retry("append ops", func(ctx context.Context) error {
			return p.store.AppendOps(ctx, p.lease, ops)
		}) {
			metrics.OpsPersisted.Add(int64(len(ops)))
		}
	}
	if j.snapshot != nil && !p.isLost {
		if p.retry("save snapshot", func(ctx context.Context) error {
			return p.store.SaveSnapshot(ctx, p.lease, j.snapSeq, j.snapshot)
		}) {
			metrics.SnapshotsSaved.Inc()
		}
	}
}

// renew extends the lease. A failure that is not ErrLost (the database is
// briefly unreachable) is only logged: the next tick tries again, and the
// lease lasts three ticks.
func (p *persister) renew() {
	if p.isLost {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
	defer cancel()
	handover, err := p.store.RenewLease(ctx, p.lease, p.ttl)
	switch {
	case errors.Is(err, lease.ErrLost):
		p.markLost()
	case err != nil:
		p.log.Warn("lease renewal failed", "err", err)
	case handover:
		p.handoverOnce.Do(func() { close(p.handover) })
	}
}

func (p *persister) markLost() {
	p.isLost = true
	metrics.LeasesLost.Inc()
	p.log.Error("room lease lost to another instance; closing the room", "epoch", p.lease.Epoch)
	p.lostOnce.Do(func() { close(p.lost) })
}

// release lets another instance take the room immediately instead of
// waiting for the lease to expire. It uses its own context: even if the
// final save gave up, freeing the room is still worth trying.
func (p *persister) release() {
	if p.isLost {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.store.ReleaseLease(ctx, p.lease); err != nil {
		p.log.Warn("lease release failed; it will expire on its own", "err", err)
	}
}

// retry calls fn until it succeeds, the lease is lost, or the persister is
// cancelled, waiting a little longer after each failure (100ms, 200ms, 400ms
// ... up to 5s), so a struggling database is not hammered. Retrying is safe
// because AppendOps and SaveSnapshot are idempotent.
func (p *persister) retry(what string, fn func(context.Context) error) bool {
	backoff := 100 * time.Millisecond
	for {
		ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
		start := time.Now()
		err := fn(ctx)
		cancel()
		if err == nil {
			metrics.PersistDuration.Observe(time.Since(start))
			return true
		}
		if errors.Is(err, lease.ErrLost) {
			p.markLost() // retrying cannot help: the room belongs to someone else
			return false
		}
		metrics.PersistErrors.Inc()
		if p.ctx.Err() != nil {
			p.log.Error("giving up on "+what, "err", err)
			return false
		}
		p.log.Warn(what+" failed, retrying", "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-p.ctx.Done():
		}
		backoff = min(2*backoff, 5*time.Second)
	}
}
