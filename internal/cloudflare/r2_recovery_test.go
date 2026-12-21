package cloudflare

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

func TestR2RecoveryWithoutMariaOrRedis(t *testing.T) {
	_, bucket := newFakeStore()
	start := func() http.Handler {
		// A fresh store discards the process cache on every restart.
		store, _ := newFakeStore()
		store.client = bucket
		return api.Server{
			Store: store, IngestToken: "test", Cache: nil,
			Now: func() time.Time { return time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC) },
		}.Handler()
	}
	server := start()
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: %d, want %d", method, path, res.Code, status)
		}
		return res
	}
	request(http.MethodGet, "/healthz", "", http.StatusOK)
	request(http.MethodPost, "/api/v1/readings", `{
		"device_id":"roof-01","source":"simulation","observed_at":"2026-12-21T01:00:00Z",
		"readings":{"am2302":{"status":"ok","values":{"temperature_c":-2,"humidity_percent":80}}}
	}`, http.StatusOK)
	if len(bucket.objects) != 1 {
		t.Fatal("reading was not persisted in R2")
	}

	server = start()
	request(http.MethodGet, "/healthz", "", http.StatusOK)
	res := request(http.MethodGet, "/api/v1/dashboard", "", http.StatusOK)
	var dashboard api.Dashboard
	if err := json.Unmarshal(res.Body.Bytes(), &dashboard); err != nil {
		t.Fatal(err)
	}
	if dashboard.Latest == nil || dashboard.Latest.Readings["am2302"].Values["temperature_c"] != float64(-2) ||
		len(dashboard.Candidates) != 7 || dashboard.Candidates[1].Status != "candidate" {
		t.Fatal("expected the saved temperature and fresh simulation candidates without Redis")
	}

	// Unreadable R2 data must not silently fall back to an empty history.
	for key := range bucket.objects {
		bucket.objects[key] = []byte("bad data")
	}
	server = start()
	request(http.MethodGet, "/api/v1/dashboard", "", http.StatusServiceUnavailable)
}
