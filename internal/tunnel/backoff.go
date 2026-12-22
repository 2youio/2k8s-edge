package tunnel

import (
	"context"
	"math/rand/v2"
	"time"
)

// stableAfter is how long a connection must last to reset the backoff.
const stableAfter = 30 * time.Second

// Backoff yields jittered, doubling delays between Min and Max (T4).
type Backoff struct {
	Min, Max time.Duration
	next     time.Duration
}

// Next returns a delay in [d/2, d], with d doubling from Min up to Max.
func (b *Backoff) Next() time.Duration {
	d := min(max(b.next, b.Min), b.Max)
	b.next = 2 * d
	return d/2 + rand.N(d/2+1)
}

// Reset starts again from Min.
func (b *Backoff) Reset() { b.next = 0 }

// Retry runs connect, which returns when its connection ends, again and again
// until ctx ends. down is told each error and the delay before the next try.
func Retry(ctx context.Context, bo Backoff, connect func(context.Context) error, down func(error, time.Duration)) {
	for {
		start := time.Now()
		err := connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) >= stableAfter {
			bo.Reset()
		}
		d := bo.Next()
		down(err, d)
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}
