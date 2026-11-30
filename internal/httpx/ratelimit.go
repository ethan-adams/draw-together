// Package httpx holds the small HTTP guards the gateway puts in front of its
// handlers: token-bucket rate limits, client IP lookup, the WebSocket origin
// check, and security headers.
package httpx

import (
	"sync"
	"time"
)

// Bucket is a token bucket: it holds up to Burst tokens and refills at Rate
// tokens per second. Allow spends tokens if there are enough.
//
// A Bucket is not safe for concurrent use. Each WebSocket connection owns its
// own buckets and touches them only from its read loop; KeyedLimiter adds the
// locking for shared buckets.
type Bucket struct {
	Rate  float64 // tokens added per second
	Burst float64 // capacity

	tokens float64
	last   time.Time
}

// NewBucket returns a full bucket.
func NewBucket(rate, burst float64) *Bucket {
	return &Bucket{Rate: rate, Burst: burst, tokens: burst}
}

// Allow spends cost tokens at time now and reports whether there were enough.
// A refused call spends nothing.
func (b *Bucket) Allow(now time.Time, cost float64) bool {
	if !b.last.IsZero() {
		b.tokens += now.Sub(b.last).Seconds() * b.Rate
		if b.tokens > b.Burst {
			b.tokens = b.Burst
		}
	}
	b.last = now
	if b.tokens < cost {
		return false
	}
	b.tokens -= cost
	return true
}

// KeyedLimiter keeps one Bucket per key (for example per client IP) and drops
// buckets that have been idle long enough to be full again.
type KeyedLimiter struct {
	rate, burst float64

	mu      sync.Mutex
	buckets map[string]*Bucket
	sweep   time.Time
}

// NewKeyedLimiter returns a limiter that gives each key rate tokens per second
// up to burst.
func NewKeyedLimiter(rate, burst float64) *KeyedLimiter {
	return &KeyedLimiter{rate: rate, burst: burst, buckets: make(map[string]*Bucket)}
}

// Allow spends one token from key's bucket at time now.
func (l *KeyedLimiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Once a minute, forget buckets that have refilled completely: they would
	// behave exactly like a new bucket, so keeping them only costs memory.
	if now.Sub(l.sweep) > time.Minute {
		full := time.Duration(l.burst / l.rate * float64(time.Second))
		for k, b := range l.buckets {
			if now.Sub(b.last) > full {
				delete(l.buckets, k)
			}
		}
		l.sweep = now
	}

	b := l.buckets[key]
	if b == nil {
		b = NewBucket(l.rate, l.burst)
		l.buckets[key] = b
	}
	return b.Allow(now, 1)
}
