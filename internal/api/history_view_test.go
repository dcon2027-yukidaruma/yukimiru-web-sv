package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type viewPayload struct {
	Revision    string       `json:"revision"`
	Step        int64        `json:"step"`
	Anchor      *time.Time   `json:"anchor"`
	Buckets     []viewBucket `json:"buckets"`
	Records     []viewRecord `json:"records"`
	RecordDates []time.Time  `json:"record_dates"`
	Reset       bool         `json:"reset"`
	Unchanged   bool         `json:"unchanged"`
}

func readView(t *testing.T, send exchange, path string) viewPayload {
	t.Helper()
	body, _ := expect(t, send, "GET", path, "", "", "", 200)
	var payload viewPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestUnitHistoryView(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cache := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer cache.Close()
	send := recorderExchange(apiServer(MariaStore{DB: db}, nil).HandlerWithRedis(t.Context(), cache))
	base := "/api/v1/history/view?device_id=roof-01&source=measured&metric=am2302:temperature_c"
	for _, suffix := range []string{
		"&state=invalid", "&page=-1", "&page=bad", "&start=2026-02-31", "&mode=bad", "&anchor=bad", "&snapshot=bad", "&since=bad", "&since=1&step=0", "&cursor=bad",
		"&anchor=2026-12-22T00:00:00Z", "&snapshot=0", "&known=", "&mode=page&since=0&step=60&known=",
		"&since=0&step=60&known=2026-12-22T00:00:00Z,2026-12-22T09:00:00%2B09:00",
	} {
		expect(t, send, "GET", base+suffix, "", "", "", 400)
	}
	expect(t, send, "GET", "/api/v1/history/view?metric=bad", "", "", "", 400)
	expect(t, send, "GET", "/api/v1/history/view?device_id=bad%20device&metric=am2302:temperature_c", "", "", "", 400)
	expect(t, recorderExchange(apiServer(historyR2Stub{}, nil).Handler()), "GET", base, "", "", "", 404)
	version := func(n int) {
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT revision FROM history_revisions").WillReturnRows(sqlmock.NewRows([]string{"revision"}).AddRow(n))
	}
	extent := func() {
		for range 2 {
			mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
		}
	}
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"observed_at", "value", "state", "error_text"}).AddRow(testNow, 12.5, "ok", nil)
	}
	full := func(n int, cached bool) {
		version(n)
		mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
		mock.ExpectQuery(".*ORDER BY observed_at DESC LIMIT").WillReturnRows(rows())
		extent()
		if !cached {
			mock.ExpectQuery(".*ORDER BY observed_at ASC").WillReturnRows(rows())
		}
		mock.ExpectCommit()
	}
	full(1, false)
	first := readView(t, send, base)
	if !first.Reset || len(first.Buckets) != 1 || first.Buckets[0].Valid != 1 || len(first.Records) != 1 {
		t.Fatal(first)
	}
	full(1, true)
	readView(t, send, base)
	version(1)
	mock.ExpectCommit()
	if !readView(t, send, base+"&since=1&step=1").Unchanged {
		t.Fatal("revision was not reused")
	}
	version(2)
	mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectQuery(".*ORDER BY observed_at DESC LIMIT").WillReturnRows(rows())
	extent()
	mock.ExpectQuery("SELECT observed_at FROM history_changes").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectQuery(".*ORDER BY observed_at ASC").WillReturnRows(rows())
	mock.ExpectCommit()
	delta := readView(t, send, base+"&since=1&step=1")
	if delta.Reset || len(delta.Buckets) != 1 {
		t.Fatal(delta)
	}
	version(2)
	mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectQuery(".*ORDER BY observed_at DESC LIMIT").WillReturnRows(rows())
	extent()
	mock.ExpectQuery("SELECT observed_at FROM history_changes").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectQuery(".*ORDER BY observed_at ASC").WillReturnRows(rows())
	mock.ExpectCommit()
	readView(t, send, base) // shared cache updates just the changed bucket
	version(2)
	mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectCommit()
	readView(t, send, base+"&mode=check")
	version(2)
	mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectQuery(".*ORDER BY observed_at DESC LIMIT").WillReturnRows(rows())
	mock.ExpectCommit()
	readView(t, send, base+"&mode=page&page=2&state=ok&anchor="+url.QueryEscape(testNow.Format(time.RFC3339Nano))+"&snapshot=1")
	mock.ExpectBegin().WillReturnError(sql.ErrConnDone)
	expect(t, send, "GET", base, "", "", "", 503)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func historyViewDatabaseContract(t *testing.T) {
	t.Helper()
	store, cache, device := realStore(t)
	send := recorderExchange(apiServer(store, cache).HandlerWithRedis(t.Context(), cache.Client))
	base := "/api/v1/history/view?device_id=" + device + "&source=measured&metric=am2302:temperature_c"
	start := testNow.Add(-6 * time.Hour)
	put := func(at time.Time, body string) {
		t.Helper()
		if _, err := store.DB.ExecContext(t.Context(), "INSERT INTO readings (device_id,source,observed_at,readings) VALUES (?,?,?,?)", device, SourceMeasured, at, body); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 300; i++ {
		body := fmt.Sprintf(`{"am2302":{"status":"ok","values":{"temperature_c":%d}}}`, i%50)
		if i%10 == 0 {
			body = `{"am2302":{"status":"not_connected","error":"disconnected"}}`
		}
		if i%10 == 1 {
			body = `{"am2302":{"status":"ok","values":{"temperature_c":"12"}}}`
		}
		put(start.Add(time.Duration(i)*time.Minute), body)
	}
	first := readView(t, send, base)
	if len(first.Records) != 25 || len(first.Buckets) > maxGraphBuckets || !first.Reset || first.Anchor == nil {
		t.Fatal("unbounded or missing initial view")
	}
	count, valid, missing := 0, 0, 0
	for _, b := range first.Buckets {
		count += b.Count
		valid += b.Valid
		missing += b.States["missing"]
	}
	if count != 300 || valid != 240 || missing != 30 {
		t.Fatalf("aggregates: total=%d valid=%d missing=%d", count, valid, missing)
	}
	filtered := readView(t, send, base+"&state=not_connected&mode=page&page=1")
	if len(filtered.Records) != 5 || filtered.Records[0].State != "not_connected" || filtered.Records[0].Error != "disconnected" {
		t.Fatal(filtered)
	}
	anchor := url.QueryEscape(first.Anchor.Format(time.RFC3339Nano))
	frozenPath := base + "&mode=page&page=1&anchor=" + anchor + "&snapshot=" + first.Revision
	frozen := readView(t, send, frozenPath)
	late := start.Add(280*time.Minute + 30*time.Second)
	put(late, `{"am2302":{"status":"ok","values":{"temperature_c":76.25}}}`)
	again := readView(t, send, frozenPath)
	for i, r := range frozen.Records {
		if !again.Records[i].Date.Equal(r.Date) {
			t.Fatal("late arrival shifted page boundary")
		}
	}
	known := []string{}
	for _, record := range first.Records {
		known = append(known, record.Date.Format(time.RFC3339Nano))
	}
	delta := readView(t, send, fmt.Sprintf("%s&since=%s&step=%d&known=%s", base, first.Revision, first.Step, url.QueryEscape(strings.Join(known, ","))))
	if len(delta.RecordDates) != 25 || len(delta.Records) != 1 || !delta.Records[0].Date.Equal(late) {
		t.Fatalf("expected only the newly visible reading: %+v", delta)
	}
	if delta.Reset || len(delta.Buckets) != 1 || delta.Revision == first.Revision {
		t.Fatal("late arrival did not produce a bounded patch", delta)
	}
	found := false
	for _, p := range delta.Buckets[0].Points {
		if p.Value != nil && *p.Value == 76.25 {
			found = true
		}
	}
	if !found {
		t.Fatal("extreme lost during aggregation")
	}
	if !readView(t, send, fmt.Sprintf("%s&since=%s&step=%d", base, delta.Revision, delta.Step)).Unchanged {
		t.Fatal("unchanged revision")
	}
	if _, err := store.DB.ExecContext(t.Context(), "UPDATE readings SET readings = ? WHERE device_id=? AND source=? AND observed_at=?", `{"am2302":{"status":"missing"}}`, device, SourceMeasured, late); err != nil {
		t.Fatal(err)
	}
	edit := readView(t, send, fmt.Sprintf("%s&since=%s&step=%d", base, delta.Revision, delta.Step))
	if edit.Reset || len(edit.Buckets) != 1 {
		t.Fatal("edit lost", edit)
	}
	if _, err := store.DB.ExecContext(t.Context(), "DELETE FROM readings WHERE device_id=? AND source=? AND observed_at=?", device, SourceMeasured, late); err != nil {
		t.Fatal(err)
	}
	deleted := readView(t, send, fmt.Sprintf("%s&since=%s&step=%d", base, edit.Revision, edit.Step))
	if deleted.Reset || len(deleted.Buckets) != 1 {
		t.Fatal("delete lost", deleted)
	}
	reloaded := readView(t, send, base)
	count = 0
	for _, b := range reloaded.Buckets {
		count += b.Count
	}
	if count != 300 {
		t.Fatalf("cached chart count %d", count)
	}
	empty := readView(t, send, base+"&start=2026-12-01&end=2026-12-01")
	if len(empty.Records) != 0 || len(empty.Buckets) != 0 {
		t.Fatal("empty range", empty)
	}
}

func historyMetricDatabaseContract(t *testing.T) {
	store, _, device := realStore(t)
	ctx := t.Context()
	body := `{"am2302":{"status":"ok","values":{"temperature_c":12.5,"humidity_percent":70}},"ds18b20":{"status":"ok","values":{"temperature_c":-1}},"hc_sr04":{"status":"ok","values":{"distance_cm":25}},"hx711_10kg":{"status":"ok","values":{"counts":100}},"hx711_5kg":{"status":"ok","values":{"counts":101}},"uart":{"status":"ok","values":{"distance_mm":1200}},"ads1115":{"status":"ok","values":{"bend_1":{"volts":1},"bend_2":{"volts":2},"rpr_220":{"volts":3}}}}`
	if _, err := store.DB.ExecContext(ctx, "INSERT INTO readings (device_id,source,observed_at,readings) VALUES (?,?,?,?)", device, SourceMeasured, testNow, body); err != nil {
		t.Fatal(err)
	}
	values := []float64{12.5, 70, -1, 25, 100, 101, 1200, 1, 2, 3}
	for name, metric := range viewMetrics {
		var id int
		var sensor, state string
		var value sql.NullFloat64
		if err := store.DB.QueryRowContext(ctx, "SELECT m.id, m.sensor, r.value, r.state FROM history_metrics m JOIN reading_metrics r ON r.metric_id=m.id WHERE m.name=? AND r.device_id=? AND r.source=? AND r.observed_at=?", name, device, SourceMeasured, testNow).Scan(&id, &sensor, &value, &state); err != nil {
			t.Fatal(err)
		}
		wantState := "ok"
		if metric.id >= 4 {
			wantState = "uncalibrated"
		}
		if id != metric.id || sensor != metric.sensor || !value.Valid || value.Float64 != values[metric.id-1] || state != wantState {
			t.Fatalf("invalid metric projection %s: id=%d sensor=%s value=%v state=%s", name, id, sensor, value, state)
		}
	}
	if _, err := store.DB.ExecContext(ctx, "UPDATE readings SET readings='{}' WHERE device_id=? AND source=? AND observed_at=?", device, SourceMeasured, testNow); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reading_metrics WHERE device_id=? AND value IS NULL AND state='missing'", device).Scan(&count); err != nil || count != len(viewMetrics) {
		t.Fatalf("missing projections: %d, %v", count, err)
	}
	if _, err := store.DB.ExecContext(ctx, "DELETE FROM readings WHERE device_id=?", device); err != nil {
		t.Fatal(err)
	}
	if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reading_metrics WHERE device_id=?", device).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphaned projections: %d, %v", count, err)
	}
}

func TestIntegrationHistoryView(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "integration" {
		t.Skip("run make test-integration")
	}
	historyViewDatabaseContract(t)
	historyMetricDatabaseContract(t)
}
func TestE2EHistoryView(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "e2e" {
		t.Skip("run make test-e2e")
	}
	historyViewDatabaseContract(t)
	historyMetricDatabaseContract(t)
}

func TestUnitHistoryViewCoalescesConcurrentRequests(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := apiServer(MariaStore{DB: db}, nil).Handler()
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT revision FROM history_revisions").WillDelayFor(150 * time.Millisecond).WillReturnRows(sqlmock.NewRows([]string{"revision"}).AddRow(1))
	mock.ExpectQuery("SELECT observed_at FROM readings").WillReturnRows(sqlmock.NewRows([]string{"observed_at"}).AddRow(testNow))
	mock.ExpectCommit()
	var workers sync.WaitGroup
	start := make(chan struct{})
	for range 32 {
		workers.Go(func() {
			<-start
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/history/view?device_id=roof-01&source=measured&metric=am2302:temperature_c&mode=check", nil))
			if w.Code != http.StatusOK {
				t.Errorf("request returned %d: %s", w.Code, w.Body.String())
			}
		})
	}
	close(start)
	workers.Wait()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
