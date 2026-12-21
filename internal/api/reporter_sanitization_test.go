package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type sanitizationReporter struct {
	reports  []error
	statuses []int
}

func (r *sanitizationReporter) Error(err error) {
	r.reports = append(r.reports, err)
}

func (r *sanitizationReporter) Request(_ string, status int, _ time.Duration) {
	r.statuses = append(r.statuses, status)
}

type panicOnSaveStore struct{ *memoryStore }

func (store panicOnSaveStore) Save(context.Context, Sample) error {
	panic(store.err)
}

func TestUnitReporterSanitization(t *testing.T) {
	const token = "dummy-ingest-token"
	const device = "private-body-marker"
	const counts = 7314829
	body := newSample(device, SourceMeasured, testNow, map[string]Reading{
		"hx711_10kg": {Status: "ok", Values: map[string]any{"counts": counts}},
	})
	cause := fmt.Errorf("Authorization: Bearer %s, body=%s", token, body)
	store := &memoryStore{err: cause}

	for _, tc := range []struct {
		name, method, path, body string
		store                    Store
		status                   int
	}{
		{"ping", "GET", "/healthz", "", store, http.StatusServiceUnavailable},
		{"history", "GET", "/api/v1/dashboard", "", store, http.StatusServiceUnavailable},
		{"save", "POST", "/api/v1/readings", body, store, http.StatusServiceUnavailable},
		{"panic", "POST", "/api/v1/readings", body, panicOnSaveStore{store}, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reporter := &sanitizationReporter{}
			server := apiServer(tc.store, nil)
			server.Reporter = reporter
			server.IngestToken = token
			response, _ := expect(t, recorderExchange(server.Handler()), tc.method, tc.path, "Bearer "+token, "application/json", tc.body, tc.status)

			if len(reporter.statuses) != 1 || reporter.statuses[0] != tc.status {
				t.Errorf("reported statuses = %v, want [%d]", reporter.statuses, tc.status)
			}
			if len(reporter.reports) != 1 || reporter.reports[0] == nil {
				t.Fatalf("expected one non-nil exception, got %d reports", len(reporter.reports))
			}
			report := reporter.reports[0]
			if errors.Is(report, cause) {
				t.Error("reported exception retains the original error")
			}
			for _, marker := range []string{token, device, strconv.Itoa(counts), body} {
				if strings.Contains(report.Error(), marker) || strings.Contains(string(response), marker) {
					t.Fatal("exception or response exposed sensitive request data")
				}
			}
			if tc.status == http.StatusInternalServerError {
				if report.Error() != "unexpected HTTP handler panic" {
					t.Error("unexpected panic classification")
				}
			} else if detail, ok := strings.CutPrefix(report.Error(), "storage operation failed "); !ok || detail == "" {
				t.Error("missing storage error classification")
			}
		})
	}
}
