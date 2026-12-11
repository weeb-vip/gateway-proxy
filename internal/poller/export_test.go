package poller

// NegativeCacheLen exposes the negative cache size to external tests.
func NegativeCacheLen(m KeyManager) int {
	return m.(keysPoller).negativeCacheLen()
}
