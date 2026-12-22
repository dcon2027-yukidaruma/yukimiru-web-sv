package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type historyPayload struct {
	Samples     []Sample       `json:"samples"`
	Entries     []historyEntry `json:"entries"`
	Next        *string        `json:"next"`
	Latest      *Sample        `json:"latest"`
	LatestEntry *historyEntry  `json:"latest_entry"`
	Revision    string         `json:"revision"`
	Sync        bool           `json:"sync"`
	Limited     bool           `json:"history_limited"`
	Unchanged   bool           `json:"unchanged"`
}

type historyR2Stub struct{ *memoryStore }

func (historyR2Stub) StorageBackend() string { return "r2" }

func TestUnitHistoryR2Transition(t *testing.T) {
	server := apiServer(historyR2Stub{}, nil)
	_, headers := expect(t, recorderExchange(server.Handler()), "GET", "/api/v1/history", "", "", "", 404)
	if headers.Get("X-Yukimiru-History-Backend") != "r2" {
		t.Fatal("R2 transition marker not returned")
	}
}

func readHistory(t *testing.T, send exchange, path string) historyPayload {
	t.Helper()
	body, headers := expect(t, send, http.MethodGet, path, "", "", "", 200)
	if headers.Get("X-Yukimiru-History-Backend") != "mariadb" || headers.Get("X-Server-Time") == "" {
		t.Fatal("missing MariaDB history headers")
	}
	var payload historyPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func checkInvalidHistory(t *testing.T, send exchange, base string, current selection) {
	t.Helper()
	for _, query := range []string{
		"&limit=0", "&limit=101", "&limit=bad", "&start=2026-02-31", "&start=2026-12-22&end=2026-12-21",
		"&before=invalid", "&before=2026-12-22T00:00:00Z&end=2026-12-21", "&cursor=wrong", "&cursor=" + url.QueryEscape(historyPrefix(current)+historySuffix(testNow)) + "&start=2026-12-23",
		"&keys=bad", "&keys=" + historySuffix(testNow) + "," + historySuffix(testNow), "&keys=" + historySuffix(testNow) + "&limit=1", "&keys=" + strings.Repeat(historySuffix(testNow)+",", 101), "&sync=1", "&sync=1&revision=&before=2026-12-21T00:00:00Z", "&keys=99999999999999999999.json",
	} {
		expect(t, send, "GET", base+query, "", "", "", 400)
	}
	expect(t, send, "GET", "/api/v1/history?device_id=invalid%20device", "", "", "", 400)
}

func TestUnitHistory(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	current := selection{device: "unit", source: SourceMeasured}
	base := "/api/v1/history?device_id=unit&source=measured"
	send := recorderExchange(apiServer(MariaStore{DB: db}, nil).Handler())
	checkInvalidHistory(t, send, base, current)
	at, older := testNow, testNow.Add(-2*time.Hour-time.Microsecond)
	const body = `{"uart":{"status":"missing"}}`
	digest := sha256.Sum256([]byte(body))
	etag := hex.EncodeToString(digest[:])
	entries := []historyEntry{{historySuffix(at), etag}, {historySuffix(older), etag}}
	meta := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"observed_at", "etag", "size"}).AddRow(at, etag, len(body)).AddRow(older, etag, len(body))
	}
	records := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(at, body).AddRow(older, body)
	}
	metaQuery := "SELECT observed_at, SHA2"
	recordQuery := "SELECT observed_at, readings FROM readings"
	mock.ExpectQuery(metaQuery).WithArgs("unit", SourceMeasured, 1001).WillReturnRows(meta())
	mock.ExpectQuery(recordQuery).WithArgs("unit", SourceMeasured, 2).WillReturnRows(records())
	first := readHistory(t, send, base+"&revision=&limit=1")
	if len(first.Samples) != 1 || first.Next == nil || first.LatestEntry == nil || *first.LatestEntry != entries[0] || first.Revision != historyRevision(entries, false) {
		t.Fatalf("unexpected first page %+v", first)
	}
	mock.ExpectQuery(recordQuery).WithArgs("unit", SourceMeasured, at, 101).WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(older, body))
	second := readHistory(t, send, base+"&cursor="+url.QueryEscape(*first.Next))
	if len(second.Samples) != 1 || second.Next != nil || second.Latest != nil {
		t.Fatal(second)
	}
	mock.ExpectQuery(metaQuery).WithArgs("unit", SourceMeasured, 1001).WillReturnRows(meta())
	manifest := readHistory(t, send, base+"&sync=1&revision=")
	if !manifest.Sync || len(manifest.Entries) != 2 {
		t.Fatal(manifest)
	}
	mock.ExpectQuery(metaQuery).WithArgs("unit", SourceMeasured, 1001).WillReturnRows(meta())
	unchanged := readHistory(t, send, base+"&sync=1&revision="+url.QueryEscape(first.Revision))
	if !unchanged.Unchanged {
		t.Fatal(unchanged)
	}
	mock.ExpectQuery(metaQuery).WithArgs("unit", SourceMeasured, 1001).WillReturnRows(meta())
	if !readHistory(t, send, base+"&revision="+url.QueryEscape(first.Revision)).Unchanged {
		t.Fatal("legacy revision not honored")
	}
	mock.ExpectQuery(recordQuery).WithArgs("unit", SourceMeasured, older, at).WillReturnRows(records())
	exact := readHistory(t, send, base+"&keys="+historySuffix(older)+","+historySuffix(at))
	if len(exact.Entries) != 2 || exact.Entries[0] != entries[1] {
		t.Fatal(exact)
	}
	mock.ExpectQuery(recordQuery).WithArgs("unit", SourceMeasured, older).WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}))
	expect(t, send, "GET", base+"&keys="+historySuffix(older), "", "", "", 503)
	mock.ExpectQuery(recordQuery).WithArgs("unit", SourceMeasured, 101).WillReturnError(sql.ErrConnDone)
	expect(t, send, "GET", base, "", "", "", 503)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUnitHistoryFullSync(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := "/api/v1/history?device_id=unit&source=measured&sync=1"
	send := recorderExchange(apiServer(MariaStore{DB: db}, nil).Handler())
	metadata := func() *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"observed_at", "etag", "size"})
		for i := 0; i <= historyLimit; i++ {
			rows.AddRow(testNow.Add(-time.Duration(i)*time.Second), "etag", 100)
		}
		return rows
	}
	mock.ExpectQuery("SELECT observed_at, SHA2").WithArgs("unit", SourceMeasured, historyLimit+1).WillReturnRows(metadata())
	legacy := readHistory(t, send, base+"&revision=")
	if !legacy.Limited || len(legacy.Entries) != historyLimit {
		t.Fatal("legacy manifest limit changed")
	}
	mock.ExpectQuery("SELECT observed_at, SHA2.*ORDER BY observed_at DESC$").WithArgs("unit", SourceMeasured).WillReturnRows(metadata())
	full := readHistory(t, send, base+"&full=1&revision=")
	if full.Limited || len(full.Entries) != historyLimit+1 || full.Entries[historyLimit][0] != historySuffix(testNow.Add(-time.Duration(historyLimit)*time.Second)) {
		t.Fatal("full manifest omitted the oldest entry")
	}
	mock.ExpectQuery("SELECT observed_at, SHA2.*ORDER BY observed_at DESC$").WithArgs("unit", SourceMeasured).WillReturnRows(metadata())
	if !readHistory(t, send, base+"&full=1&revision="+url.QueryEscape(historyRevision(full.Entries, false))).Unchanged {
		t.Fatal("full revision not recognized")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUnitHistoryCache(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mini := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	defer client.Close()
	current := selection{device: "unit", source: SourceMeasured}
	version := func(n int) {
		mock.ExpectQuery("SELECT revision FROM history_revisions").WithArgs("unit", SourceMeasured).WillReturnRows(sqlmock.NewRows([]string{"revision"}).AddRow(n))
	}
	row := func() {
		mock.ExpectQuery("SELECT observed_at, readings FROM readings").WithArgs("unit", SourceMeasured, 1).WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(testNow, `{}`))
	}
	version(1)
	row()
	first := newHistoryReader(t.Context(), MariaStore{DB: db}, client, current)
	if _, err = first.window(t.Context(), historyQuery{}, 1, false); err != nil {
		t.Fatal(err)
	}
	version(1)
	if _, err = newHistoryReader(t.Context(), MariaStore{DB: db}, client, current).window(t.Context(), historyQuery{}, 1, false); err != nil {
		t.Fatal(err)
	}
	version(2)
	row()
	if _, err = newHistoryReader(t.Context(), MariaStore{DB: db}, client, current).window(t.Context(), historyQuery{}, 1, false); err != nil {
		t.Fatal(err)
	}
	if len(mini.Keys()) != 2 {
		t.Fatal(mini.Keys())
	}
	mock.ExpectQuery("SELECT revision FROM history_revisions").WithArgs("unit", SourceMeasured).WillReturnError(sql.ErrConnDone)
	row()
	if _, err = newHistoryReader(t.Context(), MariaStore{DB: db}, client, current).window(t.Context(), historyQuery{}, 1, false); err != nil {
		t.Fatal(err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func historyDatabaseContract(t *testing.T, live bool) {
	t.Helper()
	store, cache, device := realStore(t)
	current := selection{device: device, source: SourceMeasured}
	server := apiServer(store, cache).HandlerWithRedis(t.Context(), cache.Client)
	send := recorderExchange(server)
	if live {
		httpServer := httptest.NewServer(server)
		t.Cleanup(httpServer.Close)
		send = func(req *http.Request) (*http.Response, error) {
			request, err := http.NewRequest(req.Method, httpServer.URL+req.URL.String(), req.Body)
			if err != nil {
				return nil, err
			}
			request.Header = req.Header.Clone()
			return httpServer.Client().Do(request)
		}
	}
	base := "/api/v1/history?device_id=" + device + "&source=measured"
	checkInvalidHistory(t, send, base, current)
	if initial := readHistory(t, send, base+"&sync=1&revision="); len(initial.Entries) != 0 || initial.LatestEntry != nil {
		t.Fatal(initial)
	}
	old := time.Date(2026, 12, 21, 14, 59, 59, 999999000, time.UTC)
	newest := old.Add(2 * time.Microsecond)
	put := func(at time.Time) {
		expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", newSample(device, SourceMeasured, at, map[string]Reading{}), 200)
	}
	put(old)
	put(newest)
	first := readHistory(t, send, base+"&limit=1&revision=")
	if first.Next == nil || len(first.Samples) != 1 || !first.Samples[0].ObservedAt.Equal(newest) {
		t.Fatal(first)
	}
	second := readHistory(t, send, base+"&cursor="+url.QueryEscape(*first.Next))
	if len(second.Samples) != 1 || !second.Samples[0].ObservedAt.Equal(old) || second.Latest != nil {
		t.Fatal(second)
	}
	manifest := readHistory(t, send, base+"&sync=1&revision=")
	if len(manifest.Entries) != 2 || manifest.LatestEntry == nil {
		t.Fatal(manifest)
	}
	path := base + "&sync=1&revision=" + url.QueryEscape(historyRevision(manifest.Entries, false))
	if !readHistory(t, send, path).Unchanged {
		t.Fatal("unchanged manifest not recognized")
	}
	if !readHistory(t, send, base+"&revision="+url.QueryEscape(first.Revision)).Unchanged {
		t.Fatal("legacy revision not recognized")
	}
	filtered := readHistory(t, send, base+"&start=2026-12-21&end=2026-12-21&revision=")
	if len(filtered.Samples) != 1 || filtered.Latest == nil || !filtered.Latest.ObservedAt.Equal(newest) {
		t.Fatal(filtered)
	}
	filteredManifest := readHistory(t, send, base+"&end=2026-12-21&sync=1&revision=")
	if len(filteredManifest.Entries) != 1 || filteredManifest.LatestEntry == nil || *filteredManifest.LatestEntry != *manifest.LatestEntry {
		t.Fatal(filteredManifest)
	}
	if !readHistory(t, send, base+"&start=2026-12-21&end=2026-12-21&revision="+url.QueryEscape(filtered.Revision)).Unchanged {
		t.Fatal("filtered revision not recognized")
	}
	before := readHistory(t, send, base+"&before="+url.QueryEscape(newest.Format(time.RFC3339Nano)))
	if len(before.Samples) != 1 {
		t.Fatal(before)
	}
	late := old.Add(time.Microsecond)
	put(late)
	changed := readHistory(t, send, path)
	if changed.Unchanged || len(changed.Entries) != 3 {
		t.Fatal(changed)
	}
	exact := readHistory(t, send, base+"&keys="+historySuffix(late))
	if len(exact.Samples) != 1 || exact.Entries[0] != changed.Entries[1] || !exact.Samples[0].ObservedAt.Equal(late) {
		t.Fatal(exact)
	}
	if _, err := store.DB.ExecContext(t.Context(), "DELETE FROM readings WHERE device_id = ? AND source = ? AND observed_at = ?", device, SourceMeasured, late); err != nil {
		t.Fatal(err)
	}
	if !readHistory(t, send, path).Unchanged {
		t.Fatal("delete did not invalidate Redis history")
	}
	expect(t, send, "GET", base+"&keys="+historySuffix(late), "", "", "", 503)
	if _, err := store.DB.ExecContext(t.Context(), "UPDATE readings SET readings = ? WHERE device_id = ? AND source = ? AND observed_at = ?", `{"uart":{"status":"missing"}}`, device, SourceMeasured, old); err != nil {
		t.Fatal(err)
	}
	if readHistory(t, send, path).Unchanged {
		t.Fatal("replacement did not invalidate Redis history")
	}
	lost := apiServer(lostStore(t), nil).HandlerWithRedis(context.Background(), cache.Client)
	expect(t, recorderExchange(lost), "GET", base, "", "", "", 503)
}

func TestIntegrationHistory(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "integration" {
		t.Skip("run make test-integration")
	}
	historyDatabaseContract(t, false)
}
func TestE2EHistory(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "e2e" {
		t.Skip("run make test-e2e")
	}
	historyDatabaseContract(t, true)
}
