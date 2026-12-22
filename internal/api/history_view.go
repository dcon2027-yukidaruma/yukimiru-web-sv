package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const viewPageSize = 25
const maxGraphBuckets = 256
const maxDeltaBuckets = 16

type viewMetric struct {
	sensor, key           string
	low, high             float64
	integer, uncalibrated bool
}

var viewMetrics = map[string]viewMetric{
	"am2302:temperature_c":    {"am2302", "temperature_c", -40, 80, false, false},
	"am2302:humidity_percent": {"am2302", "humidity_percent", 0, 100, false, false},
	"ds18b20:temperature_c":   {"ds18b20", "temperature_c", -55, 125, false, false},
	"hc_sr04:distance_cm":     {"hc_sr04", "distance_cm", 2, 400, false, true},
	"hx711_10kg:counts":       {"hx711_10kg", "counts", -8388608, 8388607, true, true},
	"hx711_5kg:counts":        {"hx711_5kg", "counts", -8388608, 8388607, true, true},
	"uart:distance_mm":        {"uart", "distance_mm", 20, 3000, true, true},
	"ads1115:bend_1.volts":    {"ads1115", "bend_1.volts", -4.096, 4.096, false, true},
	"ads1115:bend_2.volts":    {"ads1115", "bend_2.volts", -4.096, 4.096, false, true},
	"ads1115:rpr_220.volts":   {"ads1115", "rpr_220.volts", -4.096, 4.096, false, true},
}

type viewRecord struct {
	Date  time.Time `json:"date"`
	Value *float64  `json:"value"`
	State string    `json:"state"`
	Error string    `json:"error,omitempty"`
}

type viewPoint struct {
	Date  time.Time `json:"date"`
	Value *float64  `json:"value"`
	Break bool      `json:"break_before,omitempty"`
}

type viewBucket struct {
	Start  int64          `json:"start"`
	Count  int            `json:"count"`
	Valid  int            `json:"valid"`
	States map[string]int `json:"states"`
	Points []viewPoint    `json:"points"`
}

type bucketBuilder struct {
	viewBucket
	first, last, min, max viewPoint
}

func (b *bucketBuilder) add(r viewRecord) {
	p := viewPoint{Date: r.Date, Value: r.Value}
	if b.Count == 0 {
		b.first = p
		b.States = map[string]int{}
	}
	b.last = p
	b.Count++
	b.States[r.State]++
	if p.Value == nil {
		return
	}
	if b.Valid == 0 || *p.Value < *b.min.Value {
		b.min = p
	}
	if b.Valid == 0 || *p.Value > *b.max.Value {
		b.max = p
	}
	b.Valid++
}

func (b *bucketBuilder) finish() viewBucket {
	points := []viewPoint{b.first, b.last}
	if b.Valid > 0 {
		points = append(points, b.min, b.max)
	}
	slices.SortFunc(points, func(a, b viewPoint) int { return a.Date.Compare(b.Date) })
	b.Points = []viewPoint{}
	for _, point := range points {
		if len(b.Points) > 0 && point.Date.Equal(b.Points[len(b.Points)-1].Date) {
			continue
		}
		// A mixed bucket may contain gaps between any pair of retained extrema.
		// Do not connect them across unobserved intervals.
		point.Break = b.Valid != b.Count
		b.Points = append(b.Points, point)
	}
	return b.viewBucket
}

type viewRange struct {
	start, end, anchor time.Time
	snapshot           *uint64
}

func (r viewRange) where(current selection) (string, []any) {
	where := "device_id = ? AND source = ?"
	args := []any{current.device, current.source}
	if !r.start.IsZero() {
		where += " AND observed_at >= ?"
		args = append(args, r.start)
	}
	if !r.end.IsZero() {
		where += " AND observed_at < ?"
		args = append(args, r.end)
	}
	if !r.anchor.IsZero() {
		where += " AND observed_at <= ?"
		args = append(args, r.anchor)
	}
	return where, args
}

type viewReader struct {
	tx      *sql.Tx
	current selection
	metric  viewMetric
	period  viewRange
	cache   *redis.Client
}

func (r viewReader) projection(period viewRange) (string, []any) {
	where, args := period.where(r.current)
	if period.snapshot != nil {
		where += " AND NOT EXISTS (SELECT 1 FROM history_changes AS changes WHERE changes.device_id = readings.device_id AND changes.source = readings.source AND changes.observed_at = readings.observed_at AND changes.created_revision > ?)"
		args = append(args, *period.snapshot)
	}
	path := "$." + r.metric.sensor
	// The JSON paths and limits come exclusively from the metric allowlist.
	raw := fmt.Sprintf("JSON_EXTRACT(readings, '%s.values.%s')", path, r.metric.key)
	status := fmt.Sprintf("JSON_UNQUOTE(JSON_EXTRACT(readings, '%s.status'))", path)
	errText := fmt.Sprintf("JSON_UNQUOTE(JSON_EXTRACT(readings, '%s.error'))", path)
	numeric := "CAST(JSON_UNQUOTE(raw_value) AS DOUBLE)"
	valid := fmt.Sprintf("JSON_TYPE(raw_value) IN ('INTEGER','DOUBLE') AND %s BETWEEN %g AND %g", numeric, r.metric.low, r.metric.high)
	if r.metric.integer {
		valid += " AND " + numeric + " = TRUNCATE(" + numeric + ",0)"
	}
	projection := "SELECT observed_at, " + status + " AS status, " + raw + " AS raw_value, " + errText + " AS error_text FROM readings WHERE " + where
	values := "SELECT observed_at,status,error_text,CASE WHEN status IN ('ok','uncalibrated') AND " + valid + " THEN " + numeric + " ELSE NULL END AS value FROM (" + projection + ") AS raw_readings"
	good := "CASE WHEN status = 'uncalibrated' THEN 'uncalibrated' ELSE 'ok' END"
	if r.metric.uncalibrated {
		good = "'uncalibrated'"
	}
	return "SELECT observed_at,value,CASE WHEN status IS NULL OR status = 'missing' THEN 'missing' WHEN status IN ('not_connected','disconnected') THEN 'not_connected' WHEN status NOT IN ('ok','uncalibrated') THEN 'read_error' WHEN value IS NULL THEN 'missing' ELSE " + good + " END AS state,error_text FROM (" + values + ") AS metric_values", args
}

func scanViewRecord(rows *sql.Rows) (viewRecord, error) {
	var record viewRecord
	var value sql.NullFloat64
	var message sql.NullString
	err := rows.Scan(&record.Date, &value, &record.State, &message)
	record.Date = record.Date.UTC()
	if value.Valid {
		record.Value = &value.Float64
	}
	if message.Valid {
		record.Error = message.String
	}
	return record, err
}

func (r viewReader) page(ctx context.Context, state string, page int) ([]viewRecord, error) {
	projection, args := r.projection(r.period)
	stmt := "SELECT observed_at,value,state,error_text FROM (" + projection + ") AS metric_readings"
	if state != "all" {
		stmt += " WHERE state = ?"
		args = append(args, state)
	}
	stmt += " ORDER BY observed_at DESC LIMIT ? OFFSET ?"
	args = append(args, viewPageSize, page*viewPageSize)
	rows, err := r.tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []viewRecord{}
	for rows.Next() {
		record, err := scanViewRecord(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, record)
	}
	return result, rows.Err()
}

func bucketStart(at time.Time, step int64) int64 { return at.Unix() / step * step }

// A page delta sends the new order and only records the client has not
// already received at the requested revision.
func (r viewReader) pageChanges(ctx context.Context, records []viewRecord, since uint64, known map[time.Time]bool) ([]time.Time, []viewRecord, error) {
	dates := make([]time.Time, 0, len(records))
	args := []any{r.current.device, r.current.source, since}
	for _, record := range records {
		dates = append(dates, record.Date)
		if known[record.Date] {
			args = append(args, record.Date)
		}
	}
	changed := map[time.Time]bool{}
	if len(args) > 3 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)-3), ",")
		rows, err := r.tx.QueryContext(ctx, "SELECT observed_at FROM history_changes WHERE device_id = ? AND source = ? AND revision > ? AND observed_at IN ("+placeholders+")", args...)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var at time.Time
			if err := rows.Scan(&at); err != nil {
				return nil, nil, err
			}
			changed[at.UTC()] = true
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	updates := []viewRecord{}
	for _, record := range records {
		if !known[record.Date] || changed[record.Date] {
			updates = append(updates, record)
		}
	}
	return dates, updates, nil
}

func (r viewReader) boundary(ctx context.Context, period viewRange, direction string) (*time.Time, error) {
	where, args := period.where(r.current)
	var at time.Time
	err := r.tx.QueryRowContext(ctx, "SELECT observed_at FROM readings WHERE "+where+" ORDER BY observed_at "+direction+" LIMIT 1", args...).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	at = at.UTC()
	return &at, nil
}

func (r viewReader) extent(ctx context.Context, period viewRange) (*time.Time, *time.Time, error) {
	first, err := r.boundary(ctx, period, "ASC")
	if err != nil || first == nil {
		return nil, nil, err
	}
	last, err := r.boundary(ctx, period, "DESC")
	return first, last, err
}

func graphStep(first, last *time.Time) int64 {
	step := int64(1)
	if first != nil {
		for bucketStart(*last, step)/step-bucketStart(*first, step)/step+1 > maxGraphBuckets {
			step *= 2
		}
	}
	return step
}

func (r viewReader) graph(ctx context.Context, period viewRange, step int64) ([]viewBucket, error) {
	projection, args := r.projection(period)
	rows, err := r.tx.QueryContext(ctx, projection+" ORDER BY observed_at ASC", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []viewBucket{}
	var builder *bucketBuilder
	for rows.Next() {
		record, err := scanViewRecord(rows)
		if err != nil {
			return nil, err
		}
		start := bucketStart(record.Date, step)
		if builder == nil || builder.Start != start {
			if builder != nil {
				result = append(result, builder.finish())
			}
			builder = &bucketBuilder{viewBucket: viewBucket{Start: start}}
		}
		builder.add(record)
	}
	if builder != nil {
		result = append(result, builder.finish())
	}
	return result, rows.Err()
}

func (r viewReader) changedBuckets(ctx context.Context, since uint64, step int64) ([]int64, error) {
	where, args := r.period.where(r.current)
	// The change index enables range reads proportional to changes since the
	// last revision, including late arrivals and deleted timestamps.
	rows, err := r.tx.QueryContext(ctx, "SELECT observed_at FROM history_changes FORCE INDEX (history_changes_revision) WHERE "+where+" AND revision > ?", append(args, since)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	changed := map[int64]bool{}
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			return nil, err
		}
		changed[bucketStart(at, step)] = true
		if len(changed) > maxDeltaBuckets {
			break
		}
	}
	result := make([]int64, 0, len(changed))
	for start := range changed {
		result = append(result, start)
	}
	slices.Sort(result)
	return result, rows.Err()
}

func (r viewReader) patches(ctx context.Context, changed []int64, step int64) ([]viewBucket, error) {
	patches := []viewBucket{}
	for _, start := range changed {
		period := r.period
		begin, end := time.Unix(start, 0).UTC(), time.Unix(start+step, 0).UTC()
		if period.start.IsZero() || period.start.Before(begin) {
			period.start = begin
		}
		if period.end.IsZero() || period.end.After(end) {
			period.end = end
		}
		buckets, err := r.graph(ctx, period, step)
		if err != nil {
			return nil, err
		}
		if len(buckets) == 0 {
			patches = append(patches, viewBucket{Start: start, States: map[string]int{}, Points: []viewPoint{}})
		} else {
			patches = append(patches, buckets...)
		}
	}
	return patches, nil
}

type cachedViewGraph struct {
	Revision uint64
	Step     int64
	Buckets  []viewBucket
}

func (r viewReader) fullGraph(ctx context.Context, revision uint64, step int64, metric string) ([]viewBucket, error) {
	key := fmt.Sprintf("yukimiru:history-view:v1:%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%s:%s", r.current.device, r.current.source, metric, r.period.start.Format(time.RFC3339), r.period.end.Format(time.RFC3339)))))
	var cached cachedViewGraph
	if r.cache != nil {
		if data, err := r.cache.Get(ctx, key).Bytes(); err == nil {
			_ = json.Unmarshal(data, &cached)
		}
	}
	if cached.Step == step && cached.Revision == revision && cached.Buckets != nil {
		return cached.Buckets, nil
	}
	var buckets []viewBucket
	if cached.Step == step && cached.Revision < revision && cached.Buckets != nil {
		changed, err := r.changedBuckets(ctx, cached.Revision, step)
		if err != nil {
			return nil, err
		}
		if len(changed) <= maxDeltaBuckets {
			patches, err := r.patches(ctx, changed, step)
			if err != nil {
				return nil, err
			}
			byStart := map[int64]viewBucket{}
			for _, b := range append(cached.Buckets, patches...) {
				if b.Count == 0 {
					delete(byStart, b.Start)
				} else {
					byStart[b.Start] = b
				}
			}
			buckets = make([]viewBucket, 0, len(byStart))
			for _, b := range byStart {
				buckets = append(buckets, b)
			}
			sort.Slice(buckets, func(i, j int) bool { return buckets[i].Start < buckets[j].Start })
		}
	}
	if buckets == nil {
		var err error
		buckets, err = r.graph(ctx, r.period, step)
		if err != nil {
			return nil, err
		}
	}
	if r.cache != nil {
		if body, err := json.Marshal(cachedViewGraph{Revision: revision, Step: step, Buckets: buckets}); err == nil {
			_ = r.cache.Set(ctx, key, body, 10*time.Minute).Err()
		}
	}
	return buckets, nil
}

func (server Server) historyView(w http.ResponseWriter, r *http.Request) {
	store, ok := server.Store.(MariaStore)
	if !ok {
		fail(w, http.StatusNotFound, "history view unavailable")
		return
	}
	current := requestedSelection(r)
	if err := ValidateSelection(current.device, current.source); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	query := r.URL.Query()
	metric, ok := viewMetrics[query.Get("metric")]
	if !ok {
		fail(w, http.StatusBadRequest, "invalid history metric")
		return
	}
	state := query.Get("state")
	if state == "" {
		state = "all"
	}
	if !slices.Contains([]string{"all", "ok", "uncalibrated", "not_connected", "read_error", "missing"}, state) {
		fail(w, http.StatusBadRequest, "invalid history state")
		return
	}
	if query.Has("cursor") || query.Has("before") || query.Has("keys") || query.Has("sync") {
		fail(w, http.StatusBadRequest, "invalid history view")
		return
	}
	period, err := parseHistoryQuery(query, current)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	page := 0
	if query.Has("page") {
		page, err = strconv.Atoi(query.Get("page"))
		if err != nil || page < 0 || page > math.MaxInt32/viewPageSize {
			fail(w, http.StatusBadRequest, "invalid history page")
			return
		}
	}
	mode := query.Get("mode")
	if mode != "" && mode != "page" && mode != "check" {
		fail(w, http.StatusBadRequest, "invalid history view mode")
		return
	}
	viewPeriod := viewRange{start: period.start, end: period.end}
	if query.Has("anchor") {
		viewPeriod.anchor, err = time.Parse(time.RFC3339Nano, query.Get("anchor"))
		if err != nil || mode != "page" {
			fail(w, http.StatusBadRequest, "invalid history anchor")
			return
		}
	}
	if query.Has("snapshot") {
		snapshot, parseErr := strconv.ParseUint(query.Get("snapshot"), 10, 64)
		if parseErr != nil || mode != "page" {
			fail(w, http.StatusBadRequest, "invalid history snapshot")
			return
		}
		viewPeriod.snapshot = &snapshot
	}
	var since uint64
	var previousStep int64
	if query.Has("since") {
		since, err = strconv.ParseUint(query.Get("since"), 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "invalid history revision")
			return
		}
		previousStep, err = strconv.ParseInt(query.Get("step"), 10, 64)
		if err != nil || previousStep < 1 {
			fail(w, http.StatusBadRequest, "invalid history step")
			return
		}
	}
	var known map[time.Time]bool
	if query.Has("known") {
		known = map[time.Time]bool{}
		if mode != "" || !query.Has("since") {
			fail(w, http.StatusBadRequest, "invalid history page keys")
			return
		}
		if raw := query.Get("known"); raw != "" {
			keys := strings.Split(raw, ",")
			if len(keys) > viewPageSize {
				fail(w, http.StatusBadRequest, "invalid history page keys")
				return
			}
			for _, key := range keys {
				at, parseErr := time.Parse(time.RFC3339Nano, key)
				if parseErr != nil || known[at.UTC()] {
					fail(w, http.StatusBadRequest, "invalid history page keys")
					return
				}
				known[at.UTC()] = true
			}
		}
	}
	ctx := r.Context()
	tx, err := store.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		server.storageError(w, "history_view", err)
		return
	}
	defer tx.Rollback()
	reader := viewReader{tx: tx, current: current, metric: metric, period: viewPeriod, cache: server.historyCache}
	response, err := reader.response(ctx, query.Get("metric"), state, page, mode, query.Has("since"), since, previousStep, known)
	if err != nil {
		server.storageError(w, "history_view", err)
		return
	}
	if err := tx.Commit(); err != nil {
		server.storageError(w, "history_view", err)
		return
	}
	response["server_time"] = server.Now().UTC()
	writeJSON(w, http.StatusOK, response)
}

func (r viewReader) response(ctx context.Context, metric, state string, page int, mode string, hasSince bool, since uint64, previousStep int64, known map[time.Time]bool) (map[string]any, error) {
	var revision uint64
	err := r.tx.QueryRowContext(ctx, "SELECT revision FROM history_revisions WHERE device_id = ? AND source = ?", r.current.device, r.current.source).Scan(&revision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	result := map[string]any{"revision": strconv.FormatUint(revision, 10)}
	if mode == "check" {
		latest, err := r.boundary(ctx, viewRange{}, "DESC")
		result["latest_at"] = latest
		return result, err
	}
	if hasSince && revision == since && mode == "" {
		result["unchanged"] = true
		return result, nil
	}
	latest, err := r.boundary(ctx, viewRange{}, "DESC")
	if err != nil {
		return nil, err
	}
	result["latest_at"] = latest
	records, err := r.page(ctx, state, page)
	if err != nil {
		return nil, err
	}
	result["records"] = records
	if hasSince && since < revision && known != nil {
		dates, updates, err := r.pageChanges(ctx, records, since, known)
		if err != nil {
			return nil, err
		}
		result["record_dates"] = dates
		result["records"] = updates
	}
	result["page"] = page
	if mode == "page" {
		return result, nil
	}
	first, last, err := r.extent(ctx, r.period)
	if err != nil {
		return nil, err
	}
	step := graphStep(first, last)
	result["step"] = step
	result["anchor"] = last
	if hasSince && since < revision && previousStep == step {
		changed, err := r.changedBuckets(ctx, since, step)
		if err != nil {
			return nil, err
		}
		if len(changed) <= maxDeltaBuckets {
			buckets, err := r.patches(ctx, changed, step)
			if err != nil {
				return nil, err
			}
			result["buckets"] = buckets
			result["reset"] = false
			return result, nil
		}
	}
	buckets, err := r.fullGraph(ctx, revision, step, metric)
	if err != nil {
		return nil, err
	}
	result["buckets"] = buckets
	result["reset"] = true
	return result, nil
}
