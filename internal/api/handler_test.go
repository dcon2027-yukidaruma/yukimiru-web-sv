package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"database/sql"
	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

var testNow = time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)

type memoryStore struct {
	samples map[string]Sample
	err     error
}

func (store *memoryStore) Save(_ context.Context, sample Sample) error {
	if store.err != nil {
		return store.err
	}
	key := sample.DeviceID + sample.ObservedAt.Format(time.RFC3339Nano) + sample.Source
	if original, ok := store.samples[key]; ok && !reflect.DeepEqual(sample, original) {
		return ErrConflict
	}
	store.samples[key] = sample
	return nil
}

func (store *memoryStore) History(_ context.Context, device, source string) ([]Sample, error) {
	if store.err != nil {
		return nil, store.err
	}
	result := []Sample{}
	for _, sample := range store.samples {
		if sample.DeviceID == device && sample.Source == source {
			result = append(result, sample)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ObservedAt.Before(result[j].ObservedAt) })
	return result, nil
}

func (store *memoryStore) Ping(context.Context) error { return store.err }

type cacheMemory struct{ values map[string][]Candidate }

func (cache cacheMemory) Get(_ context.Context, key string) ([]Candidate, error) {
	return cache.values[key], nil
}
func (cache cacheMemory) Set(_ context.Context, key string, value []Candidate) error {
	cache.values[key] = value
	return nil
}

type isolatedCache struct {
	RedisCache
	prefix string
}

func (cache isolatedCache) Get(ctx context.Context, key string) ([]Candidate, error) {
	return cache.RedisCache.Get(ctx, cache.prefix+key)
}

func (cache isolatedCache) Set(ctx context.Context, key string, value []Candidate) error {
	return cache.RedisCache.Set(ctx, cache.prefix+key, value)
}

type panicStore struct{ Store }

func (panicStore) Ping(context.Context) error {
	panic("handler panic")
}

type reporter struct{ errors, requests atomic.Int32 }

func (r *reporter) Error(error)                        { r.errors.Add(1) }
func (r *reporter) Request(string, int, time.Duration) { r.requests.Add(1) }

type exchange func(*http.Request) (*http.Response, error)

func recorderExchange(handler http.Handler) exchange {
	return func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Result(), nil
	}
}

func apiServer(store Store, cache CandidateCache) Server {
	return Server{Store: store, Cache: cache, Origins: []string{"https://yukimiru.iy0306.com"}, IngestToken: "secret", Now: func() time.Time { return testNow }, Reporter: &reporter{}}
}

func expect(t *testing.T, send exchange, method, path, token, contentType, body string, status int) ([]byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Origin", "https://yukimiru.iy0306.com")
	req.Header.Set("Content-Type", contentType)
	response, err := send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != status {
		t.Fatalf("%s %s: got %d, want %d (%s)", method, path, response.StatusCode, status, data)
	}
	return data, response.Header
}

func newSample(device, source string, when time.Time, readings map[string]Reading) string {
	sample := Sample{DeviceID: device, Source: source, ObservedAt: when, Readings: readings}
	body, _ := json.Marshal(sample)
	return string(body)
}

func dashboardFor(t *testing.T, send exchange, device, source string) Dashboard {
	t.Helper()
	data, _ := expect(t, send, "GET", "/api/v1/dashboard?device_id="+device+"&source="+source, "", "", "", 200)
	var result Dashboard
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func verifyState(t *testing.T, dashboard Dashboard, sensor, status string) {
	t.Helper()
	if dashboard.SensorStates[sensor] != status {
		t.Errorf("%s: got %s want %s", sensor, dashboard.SensorStates[sensor], status)
	}
}

func contract(t *testing.T, send exchange, device string) {
	t.Helper()
	post := func(body string, status int) {
		t.Helper()
		expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", body, status)
	}
	_, header := expect(t, send, "GET", "/healthz", "", "", "", 200)
	if header.Get("Access-Control-Allow-Origin") != "https://yukimiru.iy0306.com" {
		t.Fatal(header)
	}
	expect(t, send, "OPTIONS", "/api/v1/readings", "", "", "", 204)
	expect(t, send, "POST", "/api/v1/readings", "", "application/json", "{}", 401)
	expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "text/plain", "{}", 415)
	post("{", 400)
	post("{} {}", 400)
	post("{}", 400)
	post(strings.Repeat(" ", maxBody)+"{}", 400)
	post(`{"extra":true}`, 400)
	post(newSample(device, "invalid", testNow, nil), 400)
	post(newSample("invalid device", SourceSimulation, testNow, nil), 400)
	post(newSample(device, SourceSimulation, testNow.Add(6*time.Minute), map[string]Reading{}), 400)
	post(newSample(device, SourceSimulation, time.Time{}, map[string]Reading{}), 400)
	post(newSample(device, SourceSimulation, testNow, nil), 400)
	post(newSample(device, SourceSimulation, testNow, map[string]Reading{"am2302": {Status: "invalid"}}), 400)
	expect(t, send, "GET", "/api/v1/dashboard?source=invalid", "", "", "", 400)
	expect(t, send, "GET", "/api/v1/dashboard", "", "", "", 200)
	empty := dashboardFor(t, send, device, SourceSimulation)
	if empty.Latest != nil || !empty.Stale || len(empty.History) != 0 || len(empty.Candidates) != 7 || empty.Candidates[0].Status != "unavailable" {
		t.Fatalf("empty dashboard %+v", empty)
	}
	verifyState(t, empty, "am2302", "missing")

	readings := map[string]Reading{
		"am2302":     {Status: "ok", Values: map[string]any{"temperature_c": -40, "humidity_percent": 100}},
		"ds18b20":    {Status: "ok", Values: map[string]any{"temperature_c": 125}},
		"hx711_10kg": {Status: "ok", Values: map[string]any{"counts": -8388608}},
		"hx711_5kg":  {Status: "ok", Values: map[string]any{"counts": 8388607}},
		"hc_sr04":    {Status: "ok", Values: map[string]any{"distance_cm": 400}},
		"uart":       {Status: "ok", Values: map[string]any{"distance_mm": 20}},
		"ads1115": {Status: "ok", Values: map[string]any{
			"bend_1":  map[string]any{"counts": -32768, "volts": -4.096},
			"bend_2":  map[string]any{"counts": 32767, "volts": 4.095875},
			"rpr_220": map[string]any{"counts": 0, "volts": 0},
		}},
	}
	fresh := newSample(device, SourceSimulation, testNow, readings)
	post(fresh, 200)
	post(fresh, 200)
	post(newSample(device, SourceSimulation, testNow, map[string]Reading{}), 409)
	post(newSample(device, SourceSimulation, testNow.Add(-time.Hour), map[string]Reading{
		"am2302": {Status: "disconnected"}, "ds18b20": {Status: "read_error", Values: map[string]any{"temperature_c": 123}, Error: "bus failure"},
	}), 200)
	dashboard := dashboardFor(t, send, device, SourceSimulation)
	if !dashboard.ServerTime.Equal(testNow) {
		t.Fatalf("dashboard time %v, want %v", dashboard.ServerTime, testNow)
	}
	if dashboard.Stale || dashboard.Latest == nil || len(dashboard.History) != 2 || !dashboard.Latest.ObservedAt.Equal(testNow) {
		t.Fatalf("unexpected history %+v", dashboard)
	}
	data, _ := expect(t, send, "GET", "/api/v1/dashboard?device_id="+device+"&source=simulation&history=0", "", "", "", 200)
	var summary Dashboard
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatal(err)
	}
	want := dashboard
	want.History = []Sample{}
	if !reflect.DeepEqual(summary, want) {
		t.Fatalf("latest-only dashboard after delayed observation: %+v", summary)
	}
	if dashboard.History[0].Readings["ds18b20"].Values != nil {
		t.Fatal("failed measurement exposed values")
	}
	verifyState(t, dashboard, "am2302", "ok")
	verifyState(t, dashboard, "ds18b20", "ok")
	for _, sensor := range []string{"hx711_10kg", "hx711_5kg", "hc_sr04", "uart", "ads1115"} {
		verifyState(t, dashboard, sensor, "uncalibrated")
	}
	if dashboard.Candidates[1].Status != "candidate" || dashboard.Candidates[1].Source != "simulation_forecast" || dashboard.Candidates[0].Date != "2026-12-22" {
		t.Fatalf("unexpected demo candidates %+v", dashboard.Candidates)
	}
	cached := dashboardFor(t, send, device, SourceSimulation)
	if !reflect.DeepEqual(cached.Candidates, dashboard.Candidates) {
		t.Fatal("inconsistent cache result")
	}

	post(newSample(device, SourceSimulation, testNow.Add(time.Second), map[string]Reading{
		"am2302":     {Status: "ok", Values: map[string]any{"temperature_c": 0, "humidity_percent": 101}},
		"ds18b20":    {Status: "disconnected"},
		"hx711_5kg":  {Status: "wiring_error"},
		"hx711_10kg": {Status: "uncalibrated"},
		"uart":       {Status: "ok", Values: map[string]any{"distance_mm": 19}},
		"hc_sr04":    {Status: "miswired"},
		"ads1115":    {Status: "ok", Values: map[string]any{"bend_1": map[string]any{"counts": 0, "volts": 1}}},
	}), 200)
	broken := dashboardFor(t, send, device, SourceSimulation)
	verifyState(t, broken, "am2302", "read_error")
	verifyState(t, broken, "ds18b20", "not_connected")
	verifyState(t, broken, "hx711_5kg", "read_error")
	verifyState(t, broken, "hx711_10kg", "uncalibrated")
	verifyState(t, broken, "uart", "read_error")
	verifyState(t, broken, "hc_sr04", "read_error")
	verifyState(t, broken, "ads1115", "read_error")
	if broken.Latest.Readings["am2302"].Values != nil || broken.Latest.Readings["am2302"].Status != "read_error" || broken.Latest.Readings["ads1115"].Values != nil {
		t.Fatal("invalid sensor values must be removed and marked as read errors")
	}
	if broken.Candidates[1].Status != "unavailable" {
		t.Fatal("candidate despite invalid sensor")
	}

	isolated := dashboardFor(t, send, device, SourceMeasured)
	if isolated.Latest != nil {
		t.Fatal("simulation leaked into measured data")
	}
	post(newSample(device, SourceMeasured, testNow.Add(-11*time.Minute), readings), 200)
	old := dashboardFor(t, send, device, SourceMeasured)
	if !old.Stale || old.Candidates[1].Status != "unavailable" || old.Candidates[1].Source != "none" {
		t.Fatal("stale measured data must not yield candidates")
	}
	post(newSample(device, SourceMeasured, testNow, map[string]Reading{}), 200)
	missing := dashboardFor(t, send, device, SourceMeasured)
	verifyState(t, missing, "am2302", "missing")
	if missing.Stale || missing.Candidates[0].Status != "unavailable" {
		t.Fatal("missing sensors improperly treated")
	}
}

func failureContract(t *testing.T, send exchange, device string) {
	t.Helper()
	expect(t, send, "GET", "/healthz", "", "", "", 503)
	expect(t, send, "GET", "/api/v1/dashboard", "", "", "", 503)
	expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", newSample(device, SourceSimulation, testNow, map[string]Reading{}), 503)
}

func panicContract(t *testing.T, send exchange) {
	t.Helper()
	expect(t, send, "GET", "/healthz", "", "", "", 500)
}

func TestUnitContract(t *testing.T) {
	store := &memoryStore{samples: map[string]Sample{}}
	cache := cacheMemory{values: map[string][]Candidate{}}
	server := apiServer(store, cache)
	send := recorderExchange(server.Handler())
	contract(t, send, "unit")
	store.err = errors.New("storage lost")
	failureContract(t, send, "unit")
	if server.Reporter.(*reporter).errors.Load() != 3 {
		t.Fatal("errors not reported")
	}
	panicContract(t, recorderExchange(apiServer(panicStore{}, cache).Handler()))
}

func TestUnitCacheFallback(t *testing.T) {
	dashboard := buildDashboard("unit", SourceMeasured, nil, testNow)
	if result := cachedCandidates(context.Background(), nil, dashboard, testNow); len(result) != 7 {
		t.Fatal(result)
	}
}

func realStore(t *testing.T) (MariaStore, isolatedCache, string) {
	t.Helper()
	dsn, redisURL := os.Getenv("DATABASE_DSN"), os.Getenv("REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Fatal("DATABASE_DSN and REDIS_URL required for external-service tests")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(options)
	t.Cleanup(func() { client.Close() })
	ctx := t.Context()
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	device := fmt.Sprintf("test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		// Database must be disposable; delete only samples created by this test.
		_, _ = db.ExecContext(context.Background(), "DELETE FROM readings WHERE device_id = ?", device)
	})
	return MariaStore{DB: db}, isolatedCache{
		RedisCache: RedisCache{Client: client}, prefix: device + ":",
	}, device
}

func lostStore(t *testing.T) MariaStore {
	t.Helper()
	db, err := sql.Open("mysql", os.Getenv("DATABASE_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	return MariaStore{DB: db}
}

func TestIntegrationContract(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "integration" {
		t.Skip("run make test-integration")
	}
	store, cache, device := realStore(t)
	contract(t, recorderExchange(apiServer(store, cache).Handler()), device)
	failureContract(t, recorderExchange(apiServer(lostStore(t), cache).Handler()), device)
	panicContract(t, recorderExchange(apiServer(panicStore{}, cache).Handler()))
}

func TestE2EContract(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "e2e" {
		t.Skip("run make test-e2e")
	}
	store, cache, device := realStore(t)
	start := func(store Store) exchange {
		server := httptest.NewServer(apiServer(store, cache).Handler())
		t.Cleanup(server.Close)
		return func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			request, err := http.NewRequest(req.Method, server.URL+req.URL.String(), bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			request.Header = req.Header.Clone()
			return server.Client().Do(request)
		}
	}
	contract(t, start(store), device)
	failureContract(t, start(lostStore(t)), device)
	panicContract(t, start(panicStore{}))
}

type realtimeRecorder struct {
	store   *memoryStore
	updates []Dashboard
	t       *testing.T
}

func (recorder *realtimeRecorder) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (recorder *realtimeRecorder) Publish(update Dashboard) {
	key := update.DeviceID + update.Latest.ObservedAt.Format(time.RFC3339Nano) + update.Source
	if _, ok := recorder.store.samples[key]; !ok {
		recorder.t.Fatal("published before durable save")
	}
	recorder.updates = append(recorder.updates, update)
}

func TestUnitRealtimeAfterStorage(t *testing.T) {
	store := &memoryStore{samples: make(map[string]Sample)}
	realtime := &realtimeRecorder{store: store, t: t}
	server := apiServer(store, nil)
	server.Realtime = realtime
	send := recorderExchange(server.Handler())
	body := newSample("roof-01", SourceMeasured, testNow, map[string]Reading{"uart": {Status: "ok", Values: map[string]any{"distance_mm": 100}}})
	expect(t, send, "POST", "/api/v1/realtime/session", "", "application/json", "{}", 200)
	store.err = errors.New("storage unavailable")
	expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", body, 503)
	if len(realtime.updates) != 0 {
		t.Fatal("failed save was published")
	}
	store.err = nil
	expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", body, 200)
	if len(realtime.updates) != 1 || realtime.updates[0].Latest.Readings["uart"].Values["distance_mm"] != float64(100) {
		t.Fatal("missing reading in live publication")
	}
}
