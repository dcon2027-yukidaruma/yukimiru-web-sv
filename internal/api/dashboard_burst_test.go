package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type burstStore struct {
	calls atomic.Int32
}

func (s *burstStore) Save(context.Context, Sample) error { return nil }
func (s *burstStore) Ping(context.Context) error         { return nil }
func (s *burstStore) History(ctx context.Context, device, source string) ([]Sample, error) {
	return s.Latest(ctx, device, source)
}
func (s *burstStore) Latest(_ context.Context, device, source string) ([]Sample, error) {
	s.calls.Add(1)
	// Let the whole request wave overlap as it would on a busy database.
	time.Sleep(150 * time.Millisecond)
	return []Sample{{DeviceID: device, Source: source, ObservedAt: testNow, Readings: map[string]Reading{}}}, nil
}

func TestUnitDashboardLatestBurst(t *testing.T) {
	const viewers = 1000
	store := &burstStore{}
	handler := apiServer(store, nil).Handler()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range viewers {
		wg.Go(func() {
			<-start
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/dashboard?source=measured&device_id=roof-01&history=0", nil))
			if w.Code != http.StatusOK {
				t.Errorf("dashboard returned %d", w.Code)
			}
		})
	}
	close(start)
	wg.Wait()
	calls := store.calls.Load()
	t.Logf("%d simultaneous dashboard requests: %d store reads", viewers, calls)
	if calls > 10 {
		t.Fatalf("simultaneous requests were not coalesced: %d store reads", calls)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/dashboard?source=simulation&device_id=roof-01&history=0", nil))
	if w.Code != http.StatusOK || store.calls.Load() != calls+1 {
		t.Fatal("a completed flight or another selection was reused")
	}
}

func TestUnitDashboardMicrocache(t *testing.T) {
	store := &burstStore{}
	handler := apiServer(store, nil).Handler()
	path := "/api/v1/dashboard?source=measured&device_id=roof-01&history=0&cache=1"
	for range 10 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != 200 {
			t.Fatalf("dashboard returned %d", response.Code)
		}
	}
	if store.calls.Load() != 1 {
		t.Fatalf("cached wave used %d store reads", store.calls.Load())
	}
}
