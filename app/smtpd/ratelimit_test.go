package smtpd

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/guilhermebr/gox/pkg/ratelimit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeClock lets the limiter be tested without sleeping.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestLimiter(t *testing.T, perMinute, burst int) (*limiter, *fakeClock) {
	clock := &fakeClock{t: time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)}
	l, err := newLimiter(perMinute, burst, ratelimit.WithClock(clock.now))
	require.NoError(t, err)
	return l, clock
}

func TestLimiterAllowsTheBurstThenDenies(t *testing.T) {
	l, _ := newTestLimiter(t, 60, 3)

	for i := range 3 {
		assert.True(t, l.allow("10.0.0.1"), "connection %d should be allowed", i+1)
	}
	assert.False(t, l.allow("10.0.0.1"), "the fourth connection exceeds the burst")
}

func TestLimiterRefillsOverTime(t *testing.T) {
	l, clock := newTestLimiter(t, 60, 3) // one token per second

	for range 3 {
		require.True(t, l.allow("10.0.0.1"))
	}
	require.False(t, l.allow("10.0.0.1"))

	clock.advance(2 * time.Second)

	assert.True(t, l.allow("10.0.0.1"))
	assert.True(t, l.allow("10.0.0.1"))
	assert.False(t, l.allow("10.0.0.1"), "only two tokens had accrued")
}

func TestLimiterKeepsSeparateBucketsPerIP(t *testing.T) {
	l, _ := newTestLimiter(t, 60, 2)

	require.True(t, l.allow("10.0.0.1"))
	require.True(t, l.allow("10.0.0.1"))
	require.False(t, l.allow("10.0.0.1"))

	// One noisy host must not lock everyone else out.
	assert.True(t, l.allow("10.0.0.2"))
	assert.True(t, l.allow("10.0.0.2"))
}

func TestLimiterDisabledWhenRateIsNotPositive(t *testing.T) {
	for _, perMinute := range []int{0, -1} {
		l, _ := newTestLimiter(t, perMinute, 1)
		for i := range 100 {
			assert.True(t, l.allow("10.0.0.1"), "rate %d, connection %d", perMinute, i)
		}
	}
}

func TestLimiterForgetsIdleHosts(t *testing.T) {
	// Tracking every IP forever turns the limiter into its own memory
	// exhaustion vector: an attacker cycling source addresses would grow the
	// map without bound. A fully refilled bucket carries no state, so dropping
	// it is exact rather than approximate.
	l, clock := newTestLimiter(t, 60, 3)

	for i := range 50 {
		require.True(t, l.allow(ipN(i)))
	}
	require.Equal(t, 50, l.Len())

	// Eviction is incremental. Repeated attempts from a single host must
	// reclaim all refilled buckets without adding new keys.
	clock.advance(10 * time.Minute)
	for range 50 {
		l.allow("10.99.99.99")
	}

	assert.Equal(t, 1, l.Len(), "only the host that just connected should be tracked")
}

func TestLimiterDoesNotForgetAHostThatIsStillThrottled(t *testing.T) {
	l, clock := newTestLimiter(t, 1, 3) // one token per minute — slow refill

	for range 3 {
		require.True(t, l.allow("10.0.0.1"))
	}
	require.False(t, l.allow("10.0.0.1"))

	// Past the sweep interval, but not long enough to refill three tokens.
	clock.advance(70 * time.Second)
	require.True(t, l.allow("10.0.0.2"))

	require.True(t, l.allow("10.0.0.1"))
	assert.False(t, l.allow("10.0.0.1"),
		"a throttled host must survive the sweep, or an attacker could reset "+
			"their own bucket by waiting exactly one sweep interval")
}

func TestLimiterIsSafeForConcurrentUse(t *testing.T) {
	l, _ := newTestLimiter(t, 6000, 100)

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for range 20 {
				l.allow(ipN(i % 10))
			}
		}(i)
	}
	wg.Wait()
}

// ipN builds a distinct source address for bucket-isolation tests.
func ipN(n int) string {
	return fmt.Sprintf("10.0.%d.%d", n/256, n%256)
}
