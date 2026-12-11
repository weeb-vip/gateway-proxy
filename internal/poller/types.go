package poller

import (
	"sync"
	"time"

	"github.com/weeb-vip/gateway-proxy/internal/container"
	"github.com/weeb-vip/gateway-proxy/internal/keys"
	"golang.org/x/sync/singleflight"
)

// keysPoller is a value type whose methods use value receivers, so every
// piece of mutable state lives behind a pointer and is shared by all copies.
type keysPoller struct {
	// container holds the latest key set indexed by key ID.
	container container.Container[map[string]keys.Key]
	fetcher   keys.Fetcher
	miss      *missState
	opts      Options
}

// missState guards what happens when a requested key ID is not in the cache.
type missState struct {
	// group coalesces concurrent miss-triggered refetches into one call.
	group singleflight.Group

	mu sync.Mutex
	// lastRefetch is when the last miss-triggered refetch started.
	lastRefetch time.Time
	// negative maps unknown key IDs to the time their entry expires.
	negative map[string]time.Time
}

// Options tunes how the poller reacts to unknown key IDs.
type Options struct {
	// MissRefetchMinInterval is the minimum time between two refetches
	// triggered by unknown key IDs. A miss inside the window fails fast
	// against the current cache without fetching. Zero disables the limit.
	MissRefetchMinInterval time.Duration
	// NegativeCacheTTL is how long an unknown key ID keeps failing fast
	// without triggering a refetch. Zero disables the negative cache.
	NegativeCacheTTL time.Duration
	// NegativeCacheMaxEntries bounds the negative cache so random key IDs
	// cannot grow memory without limit. Zero disables the negative cache.
	NegativeCacheMaxEntries int
	// Now returns the current time; nil means time.Now. Used by tests.
	Now func() time.Time
}

const (
	DefaultMissRefetchMinInterval  = 30 * time.Second
	DefaultNegativeCacheTTL        = 60 * time.Second
	DefaultNegativeCacheMaxEntries = 10000
)

// DefaultOptions returns the options used by Keys.
func DefaultOptions() Options {
	return Options{
		MissRefetchMinInterval:  DefaultMissRefetchMinInterval,
		NegativeCacheTTL:        DefaultNegativeCacheTTL,
		NegativeCacheMaxEntries: DefaultNegativeCacheMaxEntries,
	}
}

type KeyManager interface {
	Fetch() error
	SetupBackgroundPolling(pollingDuration time.Duration)
	FindKeyByID(id string) (*keys.Key, error)
}
