package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCameraSnowEstimate(t *testing.T) {
	now := time.Date(2027, 1, 2, 9, 1, 0, 0, time.UTC)
	type fields = map[string]any
	tests := []struct {
		name        string
		change      fields
		replacement string
		missing     bool
		expires     bool
		available   bool
	}{
		{name: "fresh", available: true},
		{name: "zero is a valid measurement", change: fields{"depth_cm": 0}, available: true},
		{name: "starts at observation", change: fields{"observed_at": now}, available: true},
		{name: "wrong device", change: fields{"device_id": "roof-02"}},
		{name: "wrong source", change: fields{"source": "simulation"}},
		{name: "wrong location", change: fields{"target": "roof_center"}},
		{name: "dark", change: fields{"status": "unavailable", "depth_cm": nil, "valid_until": nil}},
		{name: "no depth", change: fields{"depth_cm": nil}},
		{name: "negative depth", change: fields{"depth_cm": -1}},
		{name: "string depth", change: fields{"depth_cm": "27"}},
		{name: "expired", change: fields{"valid_until": now}},
		{name: "too long", change: fields{"valid_until": now.Add(3 * time.Minute)}},
		{name: "future", change: fields{"observed_at": now.Add(time.Second)}},
		{name: "non-UTC", change: fields{"observed_at": "2027-01-02T18:00:00+09:00"}},
		{name: "malformed", replacement: `{"depth_cm":`},
		{name: "oversized", replacement: strings.Repeat(" ", maxCameraSnowExport+1)},
		{name: "missing", missing: true},
		{name: "no retained value after expiry", expires: true, available: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "latest.json")
			input := fields{
				"device_id": "roof-01", "source": "camera_estimate", "target": "far_edge_center",
				"status": "provisional", "depth_cm": 27.5, "reason": "extrapolated",
				"observed_at": now.Add(-time.Minute), "valid_until": now.Add(2 * time.Minute),
				"calibration_id": "nonpublic", "image": "nonpublic",
			}
			for key, value := range test.change {
				input[key] = value
			}
			if !test.missing {
				data, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				if test.replacement != "" {
					data = []byte(test.replacement)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			current := now
			server := apiServer(nil, nil)
			server.CameraSnowEstimateFile = path
			server.Now = func() time.Time { return current }
			send := recorderExchange(server.Handler())
			read := func() cameraSnowReading {
				raw, headers := expect(t, send, http.MethodGet, "/api/v1/camera-snow-estimate", "", "", "", http.StatusOK)
				if headers.Get("Cache-Control") != "no-store" || strings.Contains(string(raw), "nonpublic") {
					t.Fatalf("unsafe response: %s, %v", raw, headers)
				}
				var reading cameraSnowReading
				if err := json.Unmarshal(raw, &reading); err != nil {
					t.Fatal(err)
				}
				if reading.DeviceID != "roof-01" || reading.Source != "camera_estimate" || reading.Target != "far_edge_center" {
					t.Fatalf("wrong camera identity: %s", raw)
				}
				return reading
			}
			checkUnavailable := func(reading cameraSnowReading) {
				if reading.Status != "unavailable" || reading.DepthCM != nil ||
					reading.ObservedAt != nil || reading.ValidUntil != nil || reading.Reason != "" {
					t.Fatalf("expected unavailable without stale data: %+v", reading)
				}
			}
			reading := read()
			if test.available {
				if reading.Status != "provisional" || reading.DepthCM == nil ||
					reading.ObservedAt == nil || reading.ValidUntil == nil || reading.Reason != "extrapolated" {
					t.Fatalf("expected fresh estimate: %+v", reading)
				}
			} else {
				checkUnavailable(reading)
			}
			if test.expires {
				current = now.Add(2 * time.Minute)
				checkUnavailable(read())
			}
		})
	}
}

func TestCameraSnowEstimateWithoutExport(t *testing.T) {
	server := apiServer(nil, nil)
	send := recorderExchange(server.Handler())
	body, _ := expect(t, send, http.MethodGet, "/api/v1/camera-snow-estimate", "", "", "", http.StatusOK)
	if !strings.Contains(string(body), `"depth_cm":null`) {
		t.Fatalf("expected missing depth: %s", body)
	}

	server.Mode = ServiceRealtime
	request, err := http.NewRequest(http.MethodGet, "/api/v1/camera-snow-estimate", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := recorderExchange(server.Handler())(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		raw, _ := io.ReadAll(response.Body)
		t.Fatalf("unexpected realtime response: %d %s", response.StatusCode, raw)
	}
}
