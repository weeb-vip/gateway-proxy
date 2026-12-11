package poller

import (
	"errors"
	"time"

	"github.com/weeb-vip/gateway-proxy/internal/container"
	"github.com/weeb-vip/gateway-proxy/internal/keys"
)

// ErrKeyNotFound is returned when a key ID is not known to key-management.
var ErrKeyNotFound = errors.New("key couldn't be found")

const refetchKey = "refetch"

func (k keysPoller) Fetch() error {
	result, err := k.fetcher.FetchKeys()
	if err != nil {
		return err
	}

	k.container.ReplaceWith(indexKeys(result))

	return nil
}

func (k keysPoller) SetupBackgroundPolling(pollDuration time.Duration) {
	go func() {
		for {
			time.Sleep(pollDuration)
			_ = k.Fetch() // we can safely ignore the error
		}
	}()
}

// FindKeyByID looks the key up in the cache. On a miss it refetches all keys
// at most once per MissRefetchMinInterval, coalescing concurrent misses into a
// single fetch, and remembers unknown IDs for NegativeCacheTTL so repeated
// lookups of the same unknown ID fail fast without touching key-management.
func (k keysPoller) FindKeyByID(id string) (*keys.Key, error) {
	if key := k.findKeyByID(id); key != nil {
		return key, nil
	}

	if k.isNegativelyCached(id) {
		return nil, ErrKeyNotFound
	}

	_, err, _ := k.miss.group.Do(refetchKey, func() (interface{}, error) {
		if !k.reserveRefetch() {
			return nil, nil
		}
		return nil, k.Fetch()
	})
	if err != nil {
		return nil, err
	}

	// A fetch (ours, a coalesced one, or a background poll) may have added the
	// key. The positive cache is always consulted first, so a stale negative
	// entry never hides a key that has since appeared.
	if key := k.findKeyByID(id); key != nil {
		return key, nil
	}

	k.addNegative(id)

	return nil, ErrKeyNotFound
}

func (k keysPoller) findKeyByID(id string) *keys.Key {
	key, ok := k.container.GetLatest()[id]
	if !ok {
		return nil
	}

	return &key
}

func (k keysPoller) now() time.Time {
	if k.opts.Now != nil {
		return k.opts.Now()
	}

	return time.Now()
}

// reserveRefetch reports whether a miss-triggered refetch may run now and,
// if so, records it so further misses inside the window skip fetching.
func (k keysPoller) reserveRefetch() bool {
	m := k.miss
	m.mu.Lock()
	defer m.mu.Unlock()

	now := k.now()
	if !m.lastRefetch.IsZero() && now.Sub(m.lastRefetch) < k.opts.MissRefetchMinInterval {
		return false
	}
	m.lastRefetch = now

	return true
}

func (k keysPoller) negativeCacheEnabled() bool {
	return k.opts.NegativeCacheTTL > 0 && k.opts.NegativeCacheMaxEntries > 0
}

func (k keysPoller) isNegativelyCached(id string) bool {
	if !k.negativeCacheEnabled() {
		return false
	}

	m := k.miss
	m.mu.Lock()
	defer m.mu.Unlock()

	expiry, ok := m.negative[id]
	if !ok {
		return false
	}
	if !k.now().Before(expiry) {
		delete(m.negative, id)
		return false
	}

	return true
}

func (k keysPoller) addNegative(id string) {
	if !k.negativeCacheEnabled() {
		return
	}

	m := k.miss
	m.mu.Lock()
	defer m.mu.Unlock()

	now := k.now()
	if _, exists := m.negative[id]; !exists && len(m.negative) >= k.opts.NegativeCacheMaxEntries {
		for kid, expiry := range m.negative {
			if !now.Before(expiry) {
				delete(m.negative, kid)
			}
		}
		// If purging expired entries did not free a good share of the space,
		// drop everything rather than scanning again on every insert. This
		// keeps inserts amortised O(1) when flooded with random IDs; the
		// rate limit still bounds refetches while the cache is rebuilt.
		if len(m.negative) > k.opts.NegativeCacheMaxEntries/2 {
			m.negative = make(map[string]time.Time)
		}
	}
	m.negative[id] = now.Add(k.opts.NegativeCacheTTL)
}

// negativeCacheLen returns the number of negative cache entries (for tests).
func (k keysPoller) negativeCacheLen() int {
	k.miss.mu.Lock()
	defer k.miss.mu.Unlock()

	return len(k.miss.negative)
}

func indexKeys(list []keys.Key) map[string]keys.Key {
	index := make(map[string]keys.Key, len(list))
	for _, key := range list {
		index[key.ID] = key
	}

	return index
}

// Keys creates a KeyManager using DefaultOptions.
func Keys(fetcher keys.Fetcher) (KeyManager, error) {
	return KeysWithOptions(fetcher, DefaultOptions())
}

// KeysWithOptions creates a KeyManager, performing the initial fetch.
func KeysWithOptions(fetcher keys.Fetcher, opts Options) (KeyManager, error) {
	key, err := fetcher.FetchKeys()
	if err != nil {
		return nil, err
	}

	return keysPoller{
		container: container.New(indexKeys(key)),
		fetcher:   fetcher,
		miss:      &missState{negative: make(map[string]time.Time)},
		opts:      opts,
	}, nil
}
