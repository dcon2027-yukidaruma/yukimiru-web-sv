package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/singleflight"
)

func TestUnitResponseCacheBoundedAndInvalidated(t *testing.T) {
	cache := newResponseCache[string, []byte](time.Minute)
	_, generation, _ := cache.get("x")
	cache.invalidate("x")
	cache.put("x", generation, []byte("old"), 3)
	if _, _, found := cache.get("x"); found {
		t.Fatal("stale response was reinserted after ingestion")
	}
	_, generation, _ = cache.get("x")
	cache.put("x", generation, []byte("fresh"), 5)
	if value, _, found := cache.get("x"); !found || string(value) != "fresh" {
		t.Fatal("missing response")
	}
	cache.put("large", generation, []byte("reject"), responseCacheBytes+1)
	if _, _, found := cache.get("large"); found {
		t.Fatal("oversized response cached")
	}
	cache.clear()
	if _, _, found := cache.get("x"); found {
		t.Fatal("cleared cache returned a response")
	}
}

func TestUnitHistorySharedResponseAndQueue(t *testing.T) {
	server := Server{historyFlights: new(singleflight.Group), historySlots: make(chan struct{}, maxConcurrentHistory), historyWaiting: make(chan struct{}, 1), historyResponses: newResponseCache[string, map[string]any](2 * time.Second)}
	var calls atomic.Int64
	read := func(context.Context) (map[string]any, error) {
		calls.Add(1)
		return map[string]any{"revision": "1"}, nil
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/history/view?cache=1&source=measured", nil)
	for range 4 {
		if _, err := server.readHistory(request, read); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("history read %d times", calls.Load())
	}
	server.historyResponses.clear()
	if _, err := server.readHistory(request, read); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("no refresh after invalidation")
	}
	server.historyWaiting <- struct{}{}
	other := httptest.NewRequest(http.MethodGet, "/api/v1/history/view?cache=1&source=simulation", nil)
	if _, err := server.readHistory(other, read); err != errHistoryBusy {
		t.Fatalf("queue saturation: %v", err)
	}
}
