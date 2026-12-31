package realtime

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Munna-Git/syncstream/internal/board"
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
// background, so the room goroutine never waits on the database.
type persister struct {
	roomID string
	store  Store
	log    *slog.Logger

	jobs   chan persistJob
	done   chan struct{}
	ctx    context.Context // cancelled to make retries give up
	cancel context.CancelFunc
}

var errFlushTimeout = errors.New("final save did not finish in time")

func startPersister(roomID string, store Store, log *slog.Logger) *persister {
	ctx, cancel := context.WithCancel(context.Background())
	p := &persister{
		roomID: roomID,
		store:  store,
		log:    log,
		jobs:   make(chan persistJob, 64),
		done:   make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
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

// finish submits the last job, waits for every queued job to be written, and
// stops the persister. It gives up after timeout.
func (p *persister) finish(j persistJob, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case p.jobs <- j:
	case <-timer.C:
		p.cancel()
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
	for j := range p.jobs {
		if len(j.ops) > 0 {
			ops := j.ops
			if p.retry("append ops", func(ctx context.Context) error {
				return p.store.AppendOps(ctx, p.roomID, ops)
			}) {
				metrics.OpsPersisted.Add(int64(len(ops)))
			}
		}
		if j.snapshot != nil {
			if p.retry("save snapshot", func(ctx context.Context) error {
				return p.store.SaveSnapshot(ctx, p.roomID, j.snapSeq, j.snapshot)
			}) {
				metrics.SnapshotsSaved.Inc()
			}
		}
	}
}

// retry calls fn until it succeeds or the persister is cancelled, waiting a
// little longer after each failure (100ms, 200ms, 400ms ... up to 5s), so a
// struggling database is not hammered. Retrying is safe because AppendOps
// and SaveSnapshot are idempotent.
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
