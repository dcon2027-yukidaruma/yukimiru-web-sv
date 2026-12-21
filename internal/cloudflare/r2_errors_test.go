package cloudflare

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/aws/smithy-go"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

// Keep these vectors in sync with yukimiru-web-front/tests/r2-observations.json.
func TestR2ObjectKeysAtJSTBoundaries(t *testing.T) {
	data, err := os.ReadFile("testdata/r2-observations.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Sample api.Sample
		Key    string
	}
	if err := json.Unmarshal(data, &vectors); err != nil || len(vectors) == 0 {
		t.Fatalf("invalid R2 test vectors: %v", err)
	}
	for _, tc := range vectors {
		if got := objectKey(tc.Sample); got != tc.Key {
			t.Errorf("key for %s: got %s, want %s", tc.Sample.ObservedAt, got, tc.Key)
		}
		store, fake := newFakeStore()
		tc.Sample.ObservedAt = tc.Sample.ObservedAt.Add(time.Microsecond)
		body, err := json.Marshal(tc.Sample)
		if err != nil {
			t.Fatal(err)
		}
		fake.objects[tc.Key] = body
		for range 2 {
			if _, err := store.History(t.Context(), tc.Sample.DeviceID, tc.Sample.Source); err == nil {
				t.Fatalf("accepted timestamp mismatch for %s", tc.Key)
			}
		}
	}
}

func TestR2ClientFailureAndRecovery(t *testing.T) {
	sample := reading(time.Now().UTC(), api.SourceMeasured)
	key := "/bucket/" + objectKey(sample)
	var probes, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == "PUT":
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("missing R2 write precondition")
			}
			if r.URL.Path == key {
				w.WriteHeader(http.StatusPreconditionFailed)
				io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
				return
			}
		case r.Method == "GET" && r.URL.Path == key:
			reads.Add(1)
		case r.Method == "GET" && r.URL.Query().Get("list-type") == "2":
			switch r.URL.Query().Get("prefix") {
			case "readings/v1/":
				if probes.Add(1) == 2 {
					io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
					return
				}
			case prefix(sample.DeviceID, api.SourceMeasured):
				io.WriteString(w, "<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>")
				return
			}
		default:
			t.Errorf("unexpected R2 request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
	}))
	defer server.Close()

	store := NewR2Store(server.URL, "bucket", "test-access", "test-secret")
	ctx := t.Context()
	assertDenied := func(err error) {
		t.Helper()
		var serviceErr smithy.APIError
		if !errors.As(err, &serviceErr) || serviceErr.ErrorCode() != "AccessDenied" {
			t.Fatalf("expected R2 AccessDenied, got %v", err)
		}
	}
	assertDenied(store.Ping(ctx))
	for range 2 {
		if err := store.Ping(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if probes.Load() != 2 {
		t.Fatalf("only a healthy probe should be cached, got %d requests", probes.Load())
	}
	store.lastHealthy = time.Now().Add(-time.Minute)
	if err := store.Ping(ctx); err != nil || probes.Load() != 2 {
		t.Fatalf("expected cached healthy probe after one minute, requests=%d err=%v", probes.Load(), err)
	}
	store.lastHealthy = time.Now().Add(-healthProbeInterval)
	assertDenied(store.Ping(ctx))
	if probes.Load() != 3 {
		t.Fatalf("expected fresh probe after five minutes, requests=%d", probes.Load())
	}
	assertDenied(store.Save(ctx, sample))
	assertDenied(store.Save(ctx, reading(sample.ObservedAt, api.SourceSimulation)))
	if reads.Load() != 1 {
		t.Fatal("expected a read to verify the rejected conditional write")
	}
	_, err := store.History(ctx, sample.DeviceID, api.SourceSimulation)
	assertDenied(err)
	_, err = store.History(ctx, sample.DeviceID, api.SourceMeasured)
	if err == nil || !strings.Contains(err.Error(), "continuation token") {
		t.Fatalf("expected missing R2 continuation token error, got %v", err)
	}
}

func TestR2RejectsInvalidObjects(t *testing.T) {
	sample := reading(time.Now().UTC(), api.SourceMeasured)
	valid, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	other := sample
	other.DeviceID = "roof-02"
	mismatched, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"oversized": append(valid, bytes.Repeat([]byte(" "), (2<<20)+1-len(valid))...),
		"corrupt":   []byte("{"),
		"device":    mismatched,
	} {
		t.Run(name, func(t *testing.T) {
			store, fake := newFakeStore()
			fake.objects[objectKey(sample)] = body
			if history, err := store.History(t.Context(), sample.DeviceID, sample.Source); err == nil || history != nil {
				t.Fatalf("invalid history returned: %v, %v", history, err)
			}
			if err := store.Save(t.Context(), sample); err == nil {
				t.Fatal("invalid existing object accepted as an identical retry")
			}
		})
	}
}

func TestR2MigrationStopsOnFailure(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, tc := range []struct {
		name     string
		data     string
		conflict bool
	}{
		{"invalid JSON", "{", false},
		{"conflicting reading", "{}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			store, _ := newFakeStore()
			sample := reading(now, api.SourceMeasured)
			if err := store.Save(t.Context(), sample); err != nil {
				t.Fatal(err)
			}
			rows := sqlmock.NewRows([]string{"device_id", "source", "observed_at", "readings"}).
				AddRow(sample.DeviceID, sample.Source, now, tc.data)
			mock.ExpectQuery("SELECT device_id").WillReturnRows(rows).RowsWillBeClosed()
			count, err := MigrateReadings(t.Context(), api.MariaStore{DB: db}, store)
			var syntax *json.SyntaxError
			if count != 0 || (tc.conflict && !errors.Is(err, api.ErrConflict)) || (!tc.conflict && !errors.As(err, &syntax)) {
				t.Fatalf("migration should fail before copying any rows, got %d, %v", count, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
