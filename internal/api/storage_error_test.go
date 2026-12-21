package api

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"reflect"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/aws/smithy-go"
	"github.com/go-sql-driver/mysql"
)

type storageReporter struct {
	reporter
	reports []error
}

func (r *storageReporter) Error(err error) { r.reports = append(r.reports, err) }

func TestUnitStorageFailureReports(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	failure := fmt.Errorf("dummy connection details: %w", context.DeadlineExceeded)
	for _, tc := range []struct{ operation, method, path, body string }{
		{"ping", "GET", "/healthz", ""},
		{"save", "POST", "/api/v1/readings", newSample("private-device", SourceMeasured, testNow, map[string]Reading{})},
		{"history", "GET", "/api/v1/dashboard?device_id=private-device", ""},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			switch tc.operation {
			case "ping":
				mock.ExpectPing().WillReturnError(failure)
			case "save":
				mock.ExpectExec("INSERT INTO readings").WillReturnError(failure)
			case "history":
				mock.ExpectQuery("SELECT observed_at, readings").WillReturnError(failure)
			}
			var logs bytes.Buffer
			original := slog.Default()
			t.Cleanup(func() { slog.SetDefault(original) })
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			server := apiServer(MariaStore{DB: db}, nil)
			capture := &storageReporter{}
			server.Reporter = capture
			data, _ := expect(t, recorderExchange(server.Handler()), tc.method, tc.path, "Bearer secret", "application/json", tc.body, 503)
			var response map[string]string
			if json.Unmarshal(data, &response) != nil || !maps.Equal(response, map[string]string{"error": "storage is unavailable"}) {
				t.Fatalf("unexpected public response %q", data)
			}
			want := "storage operation failed operation=" + tc.operation + " backend=mariadb cause=timeout"
			if len(capture.reports) != 1 || capture.reports[0].Error() != want || errors.Is(capture.reports[0], failure) {
				t.Fatalf("unexpected error report %v", capture.reports)
			}
			var record map[string]string
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			delete(record, "time")
			if !maps.Equal(record, map[string]string{
				"level": "ERROR", "msg": "storage operation failed",
				"operation": tc.operation, "backend": "mariadb", "cause": "timeout",
			}) {
				t.Fatalf("unexpected storage log %v", record)
			}
		})
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type labelledStore struct {
	Store
	label string
}

func (s labelledStore) StorageBackend() string { return s.label }

func TestUnitStorageBackend(t *testing.T) {
	if storageBackend(&memoryStore{}) != "unknown" || storageBackend(labelledStore{label: "private-bucket"}) != "unknown" {
		t.Fatal("unrecognized backend must be redacted")
	}
	if storageBackend(labelledStore{label: "r2"}) != "r2" {
		t.Fatal("R2 backend was not identified")
	}
}

func TestUnitStorageCause(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{&net.DNSError{IsTimeout: true}, "timeout"},
		{&net.DNSError{IsNotFound: true}, "connection"},
		{driver.ErrBadConn, "connection"},
		{sql.ErrConnDone, "connection"},
		{&json.SyntaxError{}, "invalid_data"},
		{&json.UnmarshalTypeError{Value: "private-value", Type: reflect.TypeFor[int]()}, "invalid_data"},
		{&mysql.MySQLError{Message: "private-message"}, "backend"},
		{&smithy.GenericAPIError{Code: "private-code"}, "backend"},
		{errors.New("private-error"), "unknown"},
	} {
		if got := storageCause(fmt.Errorf("dummy details: %w", tc.err)); got != tc.want {
			t.Errorf("%T: got %q, want %q", tc.err, got, tc.want)
		}
	}
}
