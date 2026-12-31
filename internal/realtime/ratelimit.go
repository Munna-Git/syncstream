package realtime

import "time"

// tokenBucket limits how fast one client may send messages.
//
// Picture a bucket that holds up to `burst` tokens and refills at `rate`
// tokens per second. Each message costs one token. A client may send a quick
// burst (up to the bucket size) but cannot exceed `rate` on average.
//
// Each connection's readPump owns its own bucket, so no locking is needed.
type tokenBucket struct {
	rate, burst float64
	tokens      float64
	last        time.Time
}

func newTokenBucket(rate, burst float64, now time.Time) *tokenBucket {
	return &tokenBucket{rate: rate, burst: burst, tokens: burst, last: now}
}

// allow reports whether one more message may be sent at time now.
func (b *tokenBucket) allow(now time.Time) bool {
	elapsed := now.Sub(b.last).Seconds()
	b.last = now
	b.tokens = min(b.burst, b.tokens+elapsed*b.rate)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
