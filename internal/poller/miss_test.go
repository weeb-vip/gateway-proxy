package poller_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/weeb-vip/gateway-proxy/internal/keys"
	"github.com/weeb-vip/gateway-proxy/internal/poller"
)

// countingFetcher is a thread-safe fake keys.Fetcher that counts calls and can
// block each fetch until released, to hold concurrent misses in flight.
type countingFetcher struct {
	mu    sync.Mutex
	keys  []keys.Key
	err   error
	calls atomic.Int32
	gate  chan struct{}
}

func (f *countingFetcher) FetchKeys() ([]keys.Key, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]keys.Key, len(f.keys))
	copy(out, f.keys)
	return out, f.err
}

func (f *countingFetcher) set(k []keys.Key, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys, f.err = k, err
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newPoller(t *testing.T, f *countingFetcher, clock *fakeClock, opts poller.Options) poller.KeyManager {
	t.Helper()
	opts.Now = clock.Now
	p, err := poller.KeysWithOptions(f, opts)
	require.NoError(t, err)
	f.calls.Store(0) // ignore the initial fetch
	return p
}

func baseKeys() []keys.Key {
	return []keys.Key{{ID: "id1", Body: "body1"}}
}

func TestFindKeyByIDMisses(t *testing.T) {
	opts := poller.Options{
		MissRefetchMinInterval:  30 * time.Second,
		NegativeCacheTTL:        60 * time.Second,
		NegativeCacheMaxEntries: 100,
	}

	t.Run("concurrent misses are coalesced into a single fetch", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		p := newPoller(t, f, clock, opts)
		f.gate = make(chan struct{})

		const n = 50
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, errs[i] = p.FindKeyByID(fmt.Sprintf("missing-%d", i))
			}(i)
		}
		// Wait for the one fetch to start, give the others time to pile up
		// behind it, then release it.
		require.Eventually(t, func() bool { return f.calls.Load() == 1 }, time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		close(f.gate)
		wg.Wait()

		assert.Equal(t, int32(1), f.calls.Load())
		for _, err := range errs {
			assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		}
	})

	t.Run("a repeated unknown kid within the TTL does not fetch again", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		// No rate limit, so only the negative cache can prevent the fetch.
		p := newPoller(t, f, clock, poller.Options{NegativeCacheTTL: 60 * time.Second, NegativeCacheMaxEntries: 100})

		_, err := p.FindKeyByID("junk")
		assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		assert.Equal(t, int32(1), f.calls.Load())

		clock.Advance(59 * time.Second)
		_, err = p.FindKeyByID("junk")
		assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		assert.Equal(t, int32(1), f.calls.Load())

		clock.Advance(2 * time.Second) // TTL expired
		_, err = p.FindKeyByID("junk")
		assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		assert.Equal(t, int32(2), f.calls.Load())
	})

	t.Run("miss-triggered refetches respect the rate-limit window", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		p := newPoller(t, f, clock, opts)

		_, err := p.FindKeyByID("a")
		assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		assert.Equal(t, int32(1), f.calls.Load())

		// Different kids inside the window fail fast without fetching.
		clock.Advance(10 * time.Second)
		for i := 0; i < 10; i++ {
			_, err = p.FindKeyByID(fmt.Sprintf("b-%d", i))
			assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		}
		assert.Equal(t, int32(1), f.calls.Load())

		// Known keys still resolve from the cache inside the window.
		key, err := p.FindKeyByID("id1")
		require.NoError(t, err)
		assert.Equal(t, "body1", key.Body)

		clock.Advance(21 * time.Second) // window elapsed
		_, err = p.FindKeyByID("c")
		assert.ErrorIs(t, err, poller.ErrKeyNotFound)
		assert.Equal(t, int32(2), f.calls.Load())
	})

	t.Run("a newly rotated-in kid is found on the first request after it appears", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		p := newPoller(t, f, clock, opts)

		f.set(append(baseKeys(), keys.Key{ID: "new", Body: "new-body"}), nil)
		key, err := p.FindKeyByID("new")
		require.NoError(t, err)
		assert.Equal(t, "new-body", key.Body)
		assert.Equal(t, int32(1), f.calls.Load())

		// Now cached: no further fetch.
		_, err = p.FindKeyByID("new")
		require.NoError(t, err)
		assert.Equal(t, int32(1), f.calls.Load())
	})

	t.Run("a negatively cached kid resolves immediately once a fetch contains it", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		p := newPoller(t, f, clock, opts)

		_, err := p.FindKeyByID("late")
		assert.ErrorIs(t, err, poller.ErrKeyNotFound)

		// A background poll picks the key up while the negative entry and
		// rate-limit window are both still active.
		f.set(append(baseKeys(), keys.Key{ID: "late", Body: "late-body"}), nil)
		require.NoError(t, p.Fetch())
		clock.Advance(time.Second)

		key, err := p.FindKeyByID("late")
		require.NoError(t, err)
		assert.Equal(t, "late-body", key.Body)
	})

	t.Run("the negative cache size is bounded", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		const max = 50
		p := newPoller(t, f, clock, poller.Options{
			MissRefetchMinInterval:  30 * time.Second,
			NegativeCacheTTL:        time.Hour,
			NegativeCacheMaxEntries: max,
		})

		for i := 0; i < 10*max; i++ {
			_, err := p.FindKeyByID(fmt.Sprintf("random-%d", i))
			assert.ErrorIs(t, err, poller.ErrKeyNotFound)
			assert.LessOrEqual(t, poller.NegativeCacheLen(p), max)
		}
		assert.Equal(t, int32(1), f.calls.Load())
	})

	t.Run("a failed refetch returns the error and does not negatively cache", func(t *testing.T) {
		f := &countingFetcher{keys: baseKeys()}
		clock := &fakeClock{now: time.Unix(1000, 0)}
		p := newPoller(t, f, clock, poller.Options{NegativeCacheTTL: time.Minute, NegativeCacheMaxEntries: 10})

		f.set(nil, errors.New("key-management down"))
		_, err := p.FindKeyByID("x")
		assert.EqualError(t, err, "key-management down")
		assert.Equal(t, 0, poller.NegativeCacheLen(p))

		// Cache is untouched by the failed fetch.
		_, err = p.FindKeyByID("id1")
		require.NoError(t, err)
	})
}
