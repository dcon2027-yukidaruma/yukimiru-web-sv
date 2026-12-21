package api

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestUnitMariaLatestDashboard(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	send := recorderExchange(apiServer(MariaStore{DB: db}, nil).Handler())
	const path = "/api/v1/dashboard?device_id=unit&source=measured&history=0"
	latest := func() *sqlmock.ExpectedQuery {
		return mock.ExpectQuery(`ORDER BY observed_at DESC LIMIT \?$`).WithArgs("unit", SourceMeasured, 1)
	}
	latest().WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(testNow, "{}"))
	expect(t, send, "GET", path, "", "", "", 200)
	latest().WillReturnError(sql.ErrConnDone)
	expect(t, send, "GET", path, "", "", "", 503)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUnitMariaStore(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := MariaStore{DB: db}
	ctx := t.Context()
	sample := Sample{
		DeviceID: "unit", Source: SourceMeasured, ObservedAt: testNow,
		Readings: map[string]Reading{"am2302": {Status: "missing"}},
	}
	const body = `{"am2302":{"status":"missing"}}`
	expectInsert := func() *sqlmock.ExpectedExec {
		return mock.ExpectExec("INSERT INTO readings").WithArgs(sample.DeviceID, sample.Source, sample.ObservedAt, []byte(body))
	}
	expectStored := func() *sqlmock.ExpectedQuery {
		return mock.ExpectQuery("SELECT readings FROM readings").WithArgs(sample.DeviceID, sample.Source, sample.ObservedAt)
	}
	expectInsert().WillReturnResult(sqlmock.NewResult(1, 1))
	expectStored().WillReturnRows(sqlmock.NewRows([]string{"readings"}).AddRow(body))
	if err := store.Save(ctx, sample); err != nil {
		t.Fatal(err)
	}
	expectInsert().WillReturnResult(sqlmock.NewResult(0, 0))
	expectStored().WillReturnRows(sqlmock.NewRows([]string{"readings"}).AddRow(`{}`))
	if err := store.Save(ctx, sample); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	expectInsert().WillReturnError(sql.ErrConnDone)
	if err := store.Save(ctx, sample); !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	expectInsert().WillReturnResult(sqlmock.NewResult(1, 1))
	expectStored().WillReturnError(sql.ErrNoRows)
	if err := store.Save(ctx, sample); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	expectInsert().WillReturnResult(sqlmock.NewResult(1, 1))
	expectStored().WillReturnRows(sqlmock.NewRows([]string{"readings"}).AddRow("invalid JSON"))
	if err := store.Save(ctx, sample); err == nil {
		t.Fatal("invalid SQL JSON accepted")
	}

	expectHistory := func() *sqlmock.ExpectedQuery {
		return mock.ExpectQuery("SELECT observed_at, readings FROM readings").WithArgs(sample.DeviceID, sample.Source, historyLimit)
	}
	expectHistory().WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(testNow, body).AddRow(testNow.Add(-time.Second), body))
	history, err := store.History(ctx, sample.DeviceID, sample.Source)
	if err != nil || len(history) != 2 || !history[1].ObservedAt.Equal(testNow) {
		t.Fatalf("%v %v", history, err)
	}
	expectHistory().WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow("invalid timestamp", body))
	if _, err = store.History(ctx, sample.DeviceID, sample.Source); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
	expectHistory().WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(testNow, "invalid json"))
	if _, err = store.History(ctx, sample.DeviceID, sample.Source); err == nil {
		t.Fatal("invalid history JSON accepted")
	}
	expectHistory().WillReturnRows(sqlmock.NewRows([]string{"observed_at", "readings"}).AddRow(testNow, body).RowError(0, sql.ErrConnDone))
	if _, err = store.History(ctx, sample.DeviceID, sample.Source); !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	expectHistory().WillReturnError(sql.ErrConnDone)
	if _, err = store.History(ctx, sample.DeviceID, sample.Source); !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	mock.ExpectPing()
	if err = store.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
