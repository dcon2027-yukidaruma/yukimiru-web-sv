package api

import (
	"sync"
	"time"
)

// A small opt-in microcache for public latest-only dashboard reads. The live
// stream reconciles observations immediately. Legacy callers can read uncached.
const (
	dashboardCacheTTL     = time.Second
	dashboardCacheEntries = 128
)

type dashboardEntry struct {
	body    []byte
	expires time.Time
}

type dashboardCache struct {
	mu         sync.Mutex
	entries    map[selection]dashboardEntry
	generation uint64
}

func newDashboardCache() *dashboardCache {
	return &dashboardCache{entries: make(map[selection]dashboardEntry)}
}

func (cache *dashboardCache) get(key selection) ([]byte, uint64) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, ok := cache.entries[key]
	if ok && time.Now().Before(entry.expires) {
		return entry.body, cache.generation
	}
	delete(cache.entries, key)
	return nil, cache.generation
}

func (cache *dashboardCache) put(key selection, generation uint64, body []byte) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if generation != cache.generation {
		return
	}
	if len(cache.entries) >= dashboardCacheEntries {
		clear(cache.entries)
	}
	cache.entries[key] = dashboardEntry{body, time.Now().Add(dashboardCacheTTL)}
}

func (cache *dashboardCache) invalidate(key selection) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	delete(cache.entries, key)
	cache.generation++
}
