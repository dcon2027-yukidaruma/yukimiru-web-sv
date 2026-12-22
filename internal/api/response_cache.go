package api

import (
	"sync"
	"time"
)

// Short-lived, bounded, opt-in response caches. Generations prevent a read
// started before ingestion from repopulating an invalidated cache.
const responseCacheEntries = 128
const responseCacheBytes = 8 << 20

type responseEntry[V any] struct {
	value   V
	expires time.Time
	size    int
}

type responseCache[K comparable, V any] struct {
	mu         sync.Mutex
	entries    map[K]responseEntry[V]
	generation uint64
	bytes      int
	ttl        time.Duration
}

func newResponseCache[K comparable, V any](ttl time.Duration) *responseCache[K, V] {
	return &responseCache[K, V]{entries: make(map[K]responseEntry[V]), ttl: ttl}
}

func (cache *responseCache[K, V]) remove(key K) {
	if entry, ok := cache.entries[key]; ok {
		cache.bytes -= entry.size
		delete(cache.entries, key)
	}
}
func (cache *responseCache[K, V]) get(key K) (V, uint64, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, ok := cache.entries[key]
	if ok && time.Now().Before(entry.expires) {
		return entry.value, cache.generation, true
	}
	cache.remove(key)
	var zero V
	return zero, cache.generation, false
}
func (cache *responseCache[K, V]) put(key K, generation uint64, value V, size int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if generation != cache.generation || size > responseCacheBytes {
		return
	}
	cache.remove(key)
	if len(cache.entries) >= responseCacheEntries || cache.bytes+size > responseCacheBytes {
		clear(cache.entries)
		cache.bytes = 0
	}
	cache.entries[key] = responseEntry[V]{value, time.Now().Add(cache.ttl), size}
	cache.bytes += size
}
func (cache *responseCache[K, V]) invalidate(key K) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.remove(key)
	cache.generation++
}
func (cache *responseCache[K, V]) clear() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	clear(cache.entries)
	cache.bytes = 0
	cache.generation++
}
