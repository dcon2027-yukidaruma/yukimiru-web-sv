package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUnitSnowRemovalOrigin(t *testing.T) {
	for _, origin := range []string{"%", "ftp://model", "/relative", "http://", "http://secret@model", "http://model/sub", "https://model/?key=x", "http://model?", "http://model/#x"} {
		if _, err := NewSnowRemovalService(origin); err == nil {
			t.Errorf("accepted non-origin: %s", origin)
		}
	}
}

func TestUnitSnowRemovalEnclosureSensors(t *testing.T) {
	sample := Sample{
		DeviceID: "roof-01", Source: SourceMeasured, ObservedAt: testNow,
		Readings: map[string]Reading{
			"am2302": {Status: "ok", Values: map[string]any{"temperature_c": 31.0, "humidity_percent": 48.0}},
		},
	}
	for _, tc := range []struct {
		name, status string
		temp         float64
		valid        bool
	}{
		{"subzero", "ok", -3.2, true},
		{"zero", "ok", 0, true},
		{"missing", "", 0, false},
		{"disconnected", "disconnected", 20, false},
		{"read error", "read_error", 15, false},
		{"uncalibrated", "uncalibrated", 18, false},
		{"invalid", "ok", 126, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status == "" {
				delete(sample.Readings, "ds18b20")
			} else {
				sample.Readings["ds18b20"] = Reading{Status: tc.status, Values: map[string]any{"temperature_c": tc.temp}}
			}
			got := snowRemovalValues(sample)
			if got.AirTemperatureC != nil || got.HumidityPercent != nil {
				t.Fatal("enclosure readings entered the outdoor inputs")
			}
			if (got.ProbeTemperatureC != nil) != tc.valid || (tc.valid && *got.ProbeTemperatureC != tc.temp) {
				t.Fatalf("unexpected probe reading for %q", tc.name)
			}
			am := sample.Readings["am2302"]
			if am.Status != "ok" || am.Values["temperature_c"] != 31.0 || am.Values["humidity_percent"] != 48.0 {
				t.Fatal("raw enclosure reading changed")
			}
		})
	}
	sample.Source = SourceSimulation
	got := snowRemovalValues(sample)
	if got.AirTemperatureC == nil || *got.AirTemperatureC != 31 || got.HumidityPercent == nil || *got.HumidityPercent != 48 {
		t.Fatal("simulation must keep its own air readings")
	}
}

type snowLatestStore struct {
	Store
	sample Sample
}

func (store snowLatestStore) Latest(_ context.Context, device, source string) ([]Sample, error) {
	if device == store.sample.DeviceID && source == store.sample.Source {
		return []Sample{store.sample}, nil
	}
	return nil, nil
}

func snowRemovalContract(t *testing.T, runOverHTTP, latestStore bool) {
	t.Helper()
	observed := testNow.Add(2 * time.Minute)
	sample := Sample{DeviceID: "roof-42", Source: SourceMeasured, ObservedAt: observed, Readings: map[string]Reading{
		"uart":       {Status: "uncalibrated", Values: map[string]any{"distance_mm": 902.0}},
		"hc_sr04":    {Status: "ok", Values: map[string]any{"distance_cm": 96.0}},
		"ds18b20":    {Status: "ok", Values: map[string]any{"temperature_c": -3.0}},
		"am2302":     {Status: "ok", Values: map[string]any{"temperature_c": -2.0, "humidity_percent": 80.0}},
		"hx711_10kg": {Status: "ok", Values: map[string]any{"counts": 170000.0}},
		"hx711_5kg":  {Status: "ok", Values: map[string]any{"counts": 180000.0}},
	}}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected model request: %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		var input snowRemovalRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		wantAsOf := testNow
		if r.URL.Path == "/v1/demo" {
			wantAsOf = time.Date(2026, 12, 21, 6, 0, 0, 0, jst)
		}
		if !input.AsOf.Equal(wantAsOf) {
			t.Errorf("got as_of %s, want %s", input.AsOf, wantAsOf)
		}
		switch input.DeviceID {
		case "backend-error":
			http.Error(w, "private implementation error", http.StatusInternalServerError)
		case "invalid-json":
			fmt.Fprint(w, "broken")
		case "too-big":
			fmt.Fprint(w, strings.Repeat(" ", snowRemovalResponseLimit+1))
		case "redirect":
			http.Redirect(w, r, "/v1/recommendation", http.StatusTemporaryRedirect)
		case "unknown-status":
			fmt.Fprint(w, `{"source":"simulation","status":"unknown"}`)
		case "wrong-source":
			fmt.Fprint(w, `{"source":"simulation","status":"candidate"}`)
		case "measured-candidate":
			fmt.Fprint(w, `{"source":"measured","status":"candidate"}`)
		case "roof-42":
			if r.URL.Path != "/v1/recommendation" || input.Source != SourceMeasured || len(input.Readings) != 1 {
				t.Errorf("unexpected measured request: %+v", input)
				return
			}
			reading := input.Readings[0]
			equals := func(value *float64, expected float64) bool { return value != nil && *value == expected }
			if reading.SnowMassKG != nil || !reading.ObservedAt.Equal(observed) || !equals(reading.DistanceCM, 90.2) ||
				!equals(reading.ProbeTemperatureC, -3) || !equals(reading.AirTemperatureC, -2) || !equals(reading.HumidityPercent, 80) {
				t.Errorf("unexpected measured reading: %+v", reading)
			}
			fmt.Fprint(w, `{"source":"measured","status":"unavailable","reason":"uncalibrated_mass"}`)
		case "empty-roof":
			if len(input.Readings) != 0 || input.Source != SourceMeasured {
				t.Errorf("unexpected empty observation request: %+v", input)
			}
			fmt.Fprint(w, `{"source":"measured","status":"unavailable","reason":"missing_or_invalid_reading"}`)
		default:
			if r.URL.Path != "/v1/demo" || input.DeviceID != DefaultDevice || len(input.Readings) != 0 ||
				input.Source != "" || input.ThresholdKG != 4 {
				t.Errorf("unexpected simulation request: %+v", input)
			}
			fmt.Fprint(w, `{"source":"simulation","status":"not_reached","candidate":null}`)
		}
	}))
	defer model.Close()
	service, err := NewSnowRemovalService(model.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	var store Store = snowLatestStore{sample: sample}
	if !latestStore {
		history := &memoryStore{samples: make(map[string]Sample)}
		older := sample
		older.ObservedAt = observed.Add(-time.Minute)
		older.Readings = nil
		for _, reading := range []Sample{sample, older} {
			if err := history.Save(context.Background(), reading); err != nil {
				t.Fatal(err)
			}
		}
		store = history
	}
	server := apiServer(store, nil)
	server.Now = func() time.Time { return observed }
	server.SnowRemoval = service

	handler := server.Handler()
	request := func(path string) *http.Response {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder.Result()
	}
	if runOverHTTP {
		public := httptest.NewServer(handler)
		defer public.Close()
		request = func(path string) *http.Response {
			response, err := public.Client().Get(public.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
	}

	for _, tc := range []struct {
		query  string
		status int
		body   string
	}{
		{"?threshold_kg=4", 200, "not_reached"},
		{"?source=measured&device_id=roof-42", 200, "uncalibrated_mass"},
		{"?source=measured&device_id=empty-roof", 200, "missing_or_invalid_reading"},
		{"?source=unknown", 400, "source must be"},
		{"?device_id=invalid%2fdevice", 400, "device_id must"},
		{"?threshold_kg=NaN", 400, "threshold_kg must"},
		{"?threshold_kg=15.01", 400, "threshold_kg must"},
		{"?threshold_kg=0", 400, "threshold_kg must"},
		{"?threshold_kg=winter", 400, "threshold_kg must"},
		{"?device_id=backend-error", 503, "recommendation is unavailable"},
		{"?device_id=invalid-json", 503, "recommendation is unavailable"},
		{"?device_id=too-big", 503, "recommendation is unavailable"},
		{"?device_id=redirect", 503, "recommendation is unavailable"},
		{"?device_id=unknown-status", 503, "recommendation is unavailable"},
		{"?source=measured&device_id=wrong-source", 503, "recommendation is unavailable"},
		{"?source=measured&device_id=measured-candidate", 503, "recommendation is unavailable"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			response := request("/api/v1/snow-removal/recommendation" + tc.query)
			defer response.Body.Close()
			var body json.RawMessage
			if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != tc.status || !strings.Contains(string(body), tc.body) ||
				response.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("got response %d %s", response.StatusCode, body)
			}
		})
	}
}

func TestUnitSnowRemovalContract(t *testing.T) {
	t.Run("latest store", func(t *testing.T) { snowRemovalContract(t, false, true) })
	t.Run("history store", func(t *testing.T) { snowRemovalContract(t, false, false) })
}

func TestIntegrationSnowRemovalContract(t *testing.T) { snowRemovalContract(t, false, true) }

func TestE2ESnowRemovalContract(t *testing.T) { snowRemovalContract(t, true, true) }

func TestUnitSnowRemovalFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Server)
	}{
		{"disabled", func(*Server) {}},
		{"busy", func(server *Server) {
			server.SnowRemoval = &SnowRemovalService{slots: make(chan struct{})}
		}},
		{"store unavailable", func(server *Server) {
			server.SnowRemoval, _ = NewSnowRemovalService("http://127.0.0.1")
			server.Store = &memoryStore{err: errors.New("offline")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := apiServer(nil, nil)
			tc.setup(&server)
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/snow-removal/recommendation?source=measured", nil))
			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatal(recorder.Code, recorder.Body.String())
			}
		})
	}
}

// This optional cross-service test runs in the Python CI against its built image.
func TestE2ESnowRemovalPython(t *testing.T) {
	origin := os.Getenv("SNOWFALL_E2E_URL")
	if origin == "" {
		t.Skip("SNOWFALL_E2E_URL is required for the packaged service test")
	}
	service, err := NewSnowRemovalService(origin)
	if err != nil {
		t.Fatal(err)
	}
	server := apiServer(&memoryStore{}, nil)
	server.Now = func() time.Time { return time.Date(2025, 11, 28, 21, 0, 0, 0, time.UTC) }
	server.SnowRemoval = service
	public := httptest.NewServer(server.Handler())
	defer public.Close()
	for _, tc := range []struct {
		query, source, status string
	}{
		{"?source=simulation&threshold_kg=1.35", SourceSimulation, "candidate"},
		{"?source=simulation&threshold_kg=4", SourceSimulation, "not_reached"},
		{"?source=simulation&threshold_kg=0.1", SourceSimulation, "already_reached"},
		{"?source=measured", SourceMeasured, "unavailable"},
	} {
		response, err := public.Client().Get(public.URL + "/api/v1/snow-removal/recommendation" + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		err = json.NewDecoder(response.Body).Decode(&result)
		response.Body.Close()
		if err != nil || response.StatusCode != 200 || result["source"] != tc.source || result["status"] != tc.status ||
			result["uncertainty"] != "unvalidated_on_real_snow" {
			t.Fatalf("Go → Python %s: %d %+v (%v)", tc.query, response.StatusCode, result, err)
		}
	}
}
