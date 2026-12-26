package connector

import (
	"math/rand/v2"
	"time"
)

const (
	firstDelay  = time.Second
	longestWait = time.Minute
	slowDelay   = 5 * time.Minute
	stableAfter = time.Minute
)

// backoff spreads reconnects out so that many agents do not return at once.
type backoff struct {
	failures int
}

// next returns the delay after a failure that may pass by itself: 1 s doubling
// to 60 s, half of it random.
func (b *backoff) next() time.Duration {
	delay := longestWait
	if b.failures < 6 {
		delay = firstDelay << b.failures
	}
	b.failures++
	return delay/2 + rand.N(delay/2+1)
}

// slow returns the delay after a failure that needs an operator: 5 minutes,
// give or take 30 seconds.
func (b *backoff) slow() time.Duration {
	b.failures = 0
	return slowDelay - slowDelay/10 + rand.N(slowDelay/5+1)
}

func (b *backoff) reset() { b.failures = 0 }
