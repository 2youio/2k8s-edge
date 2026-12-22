package tunnel

import (
	"math/rand/v2"
	"time"
)

// Backoff yields jittered, doubling delays between Min and Max (T4).
type Backoff struct {
	Min, Max time.Duration
	n        int
}

// Next returns a delay in [d/2, d] with d = Min·2ⁿ capped at Max, and doubles d.
func (b *Backoff) Next() time.Duration {
	d := b.Min << min(b.n, 30)
	if d <= 0 || d > b.Max {
		d = b.Max
	} else {
		b.n++
	}
	return d/2 + rand.N(d/2+1)
}

// Reset starts again from Min.
func (b *Backoff) Reset() { b.n = 0 }
