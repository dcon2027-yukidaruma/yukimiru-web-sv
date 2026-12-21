package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

func TestMonitoredDevices(t *testing.T) {
	for value, want := range map[string][]string{
		"":                   nil,
		"roof-01, Roof_02.A": {"roof-01", "Roof_02.A"},
	} {
		if got, err := monitoredDevices(value); err != nil || !slices.Equal(got, want) {
			t.Fatalf("monitoredDevices(%q) = %v, %v", value, got, err)
		}
	}
	for _, value := range []string{"roof-01,", " ", "roof:01", "roof,ROOF", strings.Repeat("a", 65)} {
		if _, err := monitoredDevices(value); err == nil {
			t.Errorf("accepted invalid configuration %q", value)
		}
	}
}

type observedStore struct {
	latest sync.Map
}

func (s *observedStore) Save(_ context.Context, sample api.Sample) error {
	s.latest.Store(sample.DeviceID+":"+sample.Source, sample)
	return nil
}

func (s *observedStore) Latest(ctx context.Context, device, source string) ([]api.Sample, error) {
	if device == "slow" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	sample, ok := s.latest.Load(device + ":" + source)
	if !ok {
		return nil, nil
	}
	return []api.Sample{sample.(api.Sample)}, nil
}

func (s *observedStore) History(ctx context.Context, device, source string) ([]api.Sample, error) {
	return s.Latest(ctx, device, source)
}

func (*observedStore) Ping(context.Context) error { return nil }

func TestMeasuredMonitorWithoutDashboard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(previous)

		const device = "roof-02"
		store := new(observedStore)
		handler := api.Server{Store: store, Now: time.Now}.Handler()
		post := func(device, source string, observed time.Time) {
			t.Helper()
			body, err := json.Marshal(api.Sample{DeviceID: device, Source: source, ObservedAt: observed, Readings: map[string]api.Reading{}})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/api/v1/readings", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("ingest returned %d: %s", w.Code, w.Body)
			}
		}
		reports := make(chan string, 2)
		stop := startMeasuredMonitor(t.Context(), store, []string{device}, func(device, state string) {
			reports <- device + "=" + state
		})
		defer stop()

		check := func(after time.Duration, state string) {
			t.Helper()
			time.Sleep(after)
			synctest.Wait()
			if len(reports) != 1 {
				t.Fatalf("got %d reports, want one", len(reports))
			}
			if got := <-reports; got != device+"="+state {
				t.Fatalf("got %s, want %s", got, state)
			}
		}
		check(0, "missing")
		post(device, api.SourceSimulation, time.Now())
		post("roof-01", api.SourceMeasured, time.Now())
		check(time.Minute, "missing")
		first := time.Now()
		post(device, api.SourceMeasured, first)
		for range 10 {
			check(time.Minute, "fresh")
		}
		check(time.Minute, "stale")
		post(device, api.SourceMeasured, first) // retry the original observation
		post(device, api.SourceSimulation, time.Now())
		check(time.Minute, "stale")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("stale measurements affected health check: %d", w.Code)
		}
		post(device, api.SourceMeasured, time.Now())
		check(time.Minute, "fresh")
		if strings.Count(logs.String(), "state=fresh") != 2 || strings.Count(logs.String(), "state=missing") != 1 || strings.Count(logs.String(), "state=stale") != 1 {
			t.Fatalf("expected one log per transition: %s", &logs)
		}
	})
}

func TestMeasuredMonitorTimeoutAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := new(observedStore)
		if err := store.Save(t.Context(), api.Sample{DeviceID: "fast", Source: api.SourceMeasured, ObservedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		reports := make(chan string, 8)
		stop := startMeasuredMonitor(t.Context(), store, []string{"slow", "fast"}, func(device, state string) {
			reports <- device + "=" + state
		})
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		time.Sleep(50 * time.Second)
		synctest.Wait()
		stop() // Cancel the in-flight second read without reporting another failure.
		close(reports)
		var got []string
		for report := range reports {
			got = append(got, report)
		}
		if !slices.Equal(got, []string{"fast=fresh", "slow=read_error", "fast=fresh"}) {
			t.Fatal(got)
		}
	})
}

type metricBuffer struct{ bytes.Buffer }

func (*metricBuffer) Close() error { return nil }

func TestMeasuredMetrics(t *testing.T) {
	for _, name := range []string{"DD_ENV", "DD_SERVICE", "DD_VERSION", "DD_ENTITY_ID"} {
		t.Setenv(name, "")
	}
	states := []string{"missing", "stale", "read_error", "fresh"}
	for _, state := range states {
		var buf metricBuffer
		client, err := statsd.NewWithWriter(&buf, statsd.WithNamespace("yukimiru.api."), statsd.WithoutTelemetry())
		if err != nil {
			t.Fatal(err)
		}
		telemetry{metrics: client}.measured("roof-02", state)
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		for _, name := range states {
			value := "0"
			if name == state {
				value = "1"
			}
			if !strings.Contains(buf.String(), "yukimiru.api.measured.state:"+value+"|g|#device_id:roof-02,state:"+name) {
				t.Fatalf("%s: incorrect gauge %s in %s", state, name, &buf)
			}
		}
	}
}
