package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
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

// Also exercise the actual HTTP request path. The pool bounds the load
// generator's TCP concurrency while all viewers' requests are outstanding.
func TestUnitDashboardHTTPBurst(t *testing.T) {
	viewers := 128
	if value := os.Getenv("YUKIMIRU_API_VIEWERS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 10000 {
			t.Fatal("invalid viewer count")
		}
		viewers = n
	}
	store := &burstStore{}
	server := httptest.NewServer(apiServer(store, nil).Handler())
	defer server.Close()
	transport := &http.Transport{MaxConnsPerHost: 128, MaxIdleConnsPerHost: 128, MaxIdleConns: 128}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 60 * time.Second}
	start := time.Now()
	var workers sync.WaitGroup
	for range viewers {
		workers.Go(func() {
			response, err := client.Get(server.URL + "/api/v1/dashboard?source=measured&device_id=roof-01&history=0&cache=1")
			if err != nil {
				t.Error(err)
				return
			}
			defer response.Body.Close()
			if _, err = io.Copy(io.Discard, response.Body); err != nil || response.StatusCode != 200 {
				t.Errorf("dashboard HTTP %d: %v", response.StatusCode, err)
			}
		})
	}
	workers.Wait()
	t.Logf("viewers=%d store_reads=%d elapsed=%s", viewers, store.calls.Load(), time.Since(start))
	if os.Getenv("YUKIMIRU_API_BASELINE") != "1" && store.calls.Load() > int32(1+time.Since(start)/time.Second) {
		t.Fatalf("too many shared store reads: %d", store.calls.Load())
	}
}
