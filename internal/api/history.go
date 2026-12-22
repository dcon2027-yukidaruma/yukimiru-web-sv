package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const historyPageSize = 100
const historyPageBytes = 4 << 20
const historyCacheTTL = time.Minute

type historyEntry [2]string

type historyRow struct {
	ObservedAt time.Time       `json:"observed_at"`
	ETag       string          `json:"etag"`
	Size       int             `json:"size"`
	Body       json.RawMessage `json:"body,omitempty"`
}

func (row historyRow) entry() historyEntry {
	return historyEntry{historySuffix(row.ObservedAt), row.ETag}
}

func (row historyRow) sample(current selection) (Sample, error) {
	sample := Sample{DeviceID: current.device, Source: current.source, ObservedAt: row.ObservedAt.UTC()}
	err := json.Unmarshal(row.Body, &sample.Readings)
	return sample, err
}

func historyPrefix(current selection) string {
	return "readings/v1/" + current.source + "/" + base64.RawURLEncoding.EncodeToString([]byte(current.device)) + "/"
}

func historySuffix(at time.Time) string {
	return fmt.Sprintf("%020d.json", int64(math.MaxInt64)-at.UnixMicro())
}

func parseHistorySuffix(key string) (time.Time, error) {
	if len(key) != 25 || !strings.HasSuffix(key, ".json") {
		return time.Time{}, errors.New("invalid history key")
	}
	value, err := strconv.ParseUint(key[:20], 10, 63)
	if err != nil {
		return time.Time{}, errors.New("invalid history key")
	}
	at := time.UnixMicro(math.MaxInt64 - int64(value)).UTC()
	if at.Year() < 2000 || at.Year() > 9999 || historySuffix(at) != key {
		return time.Time{}, errors.New("invalid history key")
	}
	return at, nil
}

type historyQuery struct {
	start, end, before, cursor time.Time
	limit                      int
	keys                       []time.Time
	sync, full                 bool
	known                      *string
}

func parseHistoryQuery(query url.Values, current selection) (historyQuery, error) {
	result := historyQuery{limit: historyPageSize, sync: query.Get("sync") == "1", full: query.Get("full") == "1"}
	if query.Has("keys") {
		for _, name := range []string{"cursor", "before", "start", "end", "sync", "revision", "limit"} {
			if query.Has(name) {
				return result, errors.New("invalid history keys")
			}
		}
		keys := strings.Split(query.Get("keys"), ",")
		if len(keys) > historyPageSize {
			return result, errors.New("invalid history keys")
		}
		seen := map[time.Time]bool{}
		for _, key := range keys {
			at, err := parseHistorySuffix(key)
			if err != nil || seen[at] {
				return result, errors.New("invalid history keys")
			}
			seen[at] = true
			result.keys = append(result.keys, at)
		}
		return result, nil
	}
	if query.Has("limit") {
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > historyPageSize {
			return result, errors.New("invalid history limit")
		}
		result.limit = limit
	}
	for name, destination := range map[string]*time.Time{"start": &result.start, "end": &result.end} {
		if raw := query.Get(name); raw != "" {
			at, err := time.ParseInLocation("2006-01-02", raw, jst)
			if err != nil || at.Format("2006-01-02") != raw {
				return result, errors.New("invalid observation period")
			}
			*destination = at.UTC()
		}
	}
	if !result.end.IsZero() {
		if !result.start.IsZero() && result.start.After(result.end) {
			return result, errors.New("invalid observation period")
		}
		result.end = result.end.AddDate(0, 0, 1)
	}
	if query.Has("before") {
		at, err := time.Parse(time.RFC3339Nano, query.Get("before"))
		if err != nil {
			return result, errors.New("invalid history boundary")
		}
		result.before = at.UTC().Truncate(time.Microsecond)
		if !result.inPeriod(result.before) {
			return result, errors.New("invalid history boundary")
		}
	}
	if cursor := query.Get("cursor"); cursor != "" {
		suffix, ok := strings.CutPrefix(cursor, historyPrefix(current))
		at, err := parseHistorySuffix(suffix)
		if !ok || err != nil || !result.inPeriod(at) || (!result.before.IsZero() && !at.Before(result.before)) {
			return result, errors.New("invalid history cursor")
		}
		result.cursor = at
	}
	if result.cursor.IsZero() && query.Has("revision") {
		known := query.Get("revision")
		result.known = &known
	}
	if result.sync && (!result.cursor.IsZero() || !result.before.IsZero() || result.known == nil) {
		return result, errors.New("invalid history sync")
	}
	return result, nil
}

func (query historyQuery) inPeriod(at time.Time) bool {
	return (query.start.IsZero() || !at.Before(query.start)) && (query.end.IsZero() || at.Before(query.end))
}

func (query historyQuery) filtered() bool {
	return !query.start.IsZero() || !query.end.IsZero() || !query.before.IsZero()
}

// The database revision is advanced by triggers in the same transaction as
// every insert, update or delete. A stale Redis value therefore cannot become
// visible again after a late arrival or an interrupted cache operation.
type historyReader struct {
	db      *sql.DB
	cache   *redis.Client
	current selection
	version string
}

func newHistoryReader(ctx context.Context, store MariaStore, cache *redis.Client, current selection) historyReader {
	reader := historyReader{db: store.DB, cache: cache, current: current}
	if cache != nil {
		var revision uint64
		err := store.DB.QueryRowContext(ctx, "SELECT revision FROM history_revisions WHERE device_id = ? AND source = ?", current.device, current.source).Scan(&revision)
		if err == nil || errors.Is(err, sql.ErrNoRows) {
			reader.version = strconv.FormatUint(revision, 10)
		}
	}
	return reader
}

// Reuse bounded SQL results between viewers. When Redis is unavailable, SQL
// remains authoritative and no cache operation can prevent a successful read.
func (reader historyReader) query(ctx context.Context, statement string, args []any, metadata bool) ([]historyRow, error) {
	var cacheKey string
	if reader.version != "" {
		encoded, err := json.Marshal(args)
		if err == nil {
			digest := sha256.Sum256(append([]byte(statement+":"+reader.version+":"), encoded...))
			cacheKey = "yukimiru:history:v1:" + hex.EncodeToString(digest[:])
			if data, err := reader.cache.Get(ctx, cacheKey).Bytes(); err == nil {
				var cached []historyRow
				if json.Unmarshal(data, &cached) == nil && cached != nil {
					return cached, nil
				}
			}
		}
	}
	rows, err := reader.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []historyRow{}
	for rows.Next() {
		var row historyRow
		if metadata {
			err = rows.Scan(&row.ObservedAt, &row.ETag, &row.Size)
		} else {
			var body []byte
			err = rows.Scan(&row.ObservedAt, &body)
			row.Body = body
			digest := sha256.Sum256(body)
			row.ETag = hex.EncodeToString(digest[:])
			row.Size = len(body)
		}
		if err != nil {
			return nil, err
		}
		row.ObservedAt = row.ObservedAt.UTC()
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if cacheKey != "" {
		if data, err := json.Marshal(result); err == nil && len(data) <= historyPageBytes {
			_ = reader.cache.Set(ctx, cacheKey, data, historyCacheTTL).Err()
		}
	}
	return result, nil
}

func (reader historyReader) window(ctx context.Context, query historyQuery, limit int, metadata bool) ([]historyRow, error) {
	columns := "observed_at, readings"
	if metadata {
		columns = "observed_at, SHA2(readings, 256), OCTET_LENGTH(readings)"
	}
	statement := "SELECT " + columns + " FROM readings WHERE device_id = ? AND source = ?"
	args := []any{reader.current.device, reader.current.source}
	if !query.start.IsZero() {
		statement += " AND observed_at >= ?"
		args = append(args, query.start)
	}
	for _, at := range []time.Time{query.end, query.before, query.cursor} {
		if !at.IsZero() {
			statement += " AND observed_at < ?"
			args = append(args, at)
		}
	}
	statement += " ORDER BY observed_at DESC"
	if limit > 0 {
		statement += " LIMIT ?"
		args = append(args, limit)
	}
	return reader.query(ctx, statement, args, metadata)
}

func (reader historyReader) exact(ctx context.Context, keys []time.Time) ([]historyRow, error) {
	args := []any{reader.current.device, reader.current.source}
	for _, key := range keys {
		args = append(args, key)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")
	statement := "SELECT observed_at, readings FROM readings WHERE device_id = ? AND source = ? AND observed_at IN (" + placeholders + ")"
	rows, err := reader.query(ctx, statement, args, false)
	if err != nil {
		return nil, err
	}
	byTime := map[time.Time]historyRow{}
	for _, row := range rows {
		byTime[row.ObservedAt] = row
	}
	ordered := make([]historyRow, 0, len(keys))
	for _, key := range keys {
		row, ok := byTime[key]
		if !ok {
			return nil, errors.New("history reading changed during synchronization")
		}
		ordered = append(ordered, row)
	}
	return ordered, nil
}

func historyEntries(rows []historyRow) []historyEntry {
	entries := make([]historyEntry, len(rows))
	for index, row := range rows {
		entries[index] = row.entry()
	}
	return entries
}

func historyRevision(entries []historyEntry, limited bool) string {
	body, _ := json.Marshal([]any{entries, limited})
	digest := sha256.Sum256(body)
	return base64.StdEncoding.EncodeToString(digest[:])
}

func firstEntry(rows []historyRow) *historyEntry {
	if len(rows) == 0 {
		return nil
	}
	entry := rows[0].entry()
	return &entry
}

func (reader historyReader) samples(rows []historyRow, limit int) ([]Sample, []historyEntry, error) {
	samples := []Sample{}
	entries := []historyEntry{}
	bytes := 0
	for _, row := range rows {
		if len(samples) == limit || (len(samples) > 0 && bytes+row.Size > historyPageBytes) {
			break
		}
		sample, err := row.sample(reader.current)
		if err != nil {
			return nil, nil, err
		}
		samples = append(samples, sample)
		entries = append(entries, row.entry())
		bytes += row.Size
	}
	return samples, entries, nil
}

func (reader historyReader) response(ctx context.Context, query historyQuery) (map[string]any, error) {
	if query.keys != nil {
		rows, err := reader.exact(ctx, query.keys)
		if err != nil {
			return nil, err
		}
		samples, entries, err := reader.samples(rows, len(query.keys))
		return map[string]any{"samples": samples, "entries": entries}, err
	}
	var revision string
	if query.known != nil {
		limit := historyLimit + 1
		if query.sync && query.full {
			limit = 0
		}
		rows, err := reader.window(ctx, query, limit, true)
		if err != nil {
			return nil, err
		}
		limited := limit > 0 && len(rows) > historyLimit
		if limited {
			rows = rows[:historyLimit]
		}
		entries := historyEntries(rows)
		revision = historyRevision(entries, limited)
		if query.sync {
			latest := rows
			if query.filtered() {
				latest, err = reader.window(ctx, historyQuery{}, 1, true)
				if err != nil {
					return nil, err
				}
			}
			response := map[string]any{"sync": true, "history_limited": limited, "latest_entry": firstEntry(latest)}
			if revision == *query.known {
				response["unchanged"] = true
			} else {
				response["entries"] = entries
			}
			return response, nil
		}
		if revision == *query.known {
			var latest *Sample
			if query.filtered() {
				rows, err := reader.window(ctx, historyQuery{}, 1, false)
				if err != nil {
					return nil, err
				}
				if len(rows) > 0 {
					sample, err := rows[0].sample(reader.current)
					if err != nil {
						return nil, err
					}
					latest = &sample
				}
			}
			return map[string]any{"unchanged": true, "latest": latest}, nil
		}
	}
	rows, err := reader.window(ctx, query, query.limit+1, false)
	if err != nil {
		return nil, err
	}
	samples, entries, err := reader.samples(rows, query.limit)
	if err != nil {
		return nil, err
	}
	var next *string
	if len(samples) > 0 && len(samples) < len(rows) {
		key := historyPrefix(reader.current) + entries[len(entries)-1][0]
		next = &key
	}
	var latest *Sample
	var latestEntry *historyEntry
	if query.cursor.IsZero() {
		if query.filtered() {
			rows, err = reader.window(ctx, historyQuery{}, 1, false)
			if err != nil {
				return nil, err
			}
		}
		if len(rows) > 0 {
			sample, err := rows[0].sample(reader.current)
			if err != nil {
				return nil, err
			}
			latest = &sample
			latestEntry = firstEntry(rows)
		}
	}
	response := map[string]any{"samples": samples, "entries": entries, "next": next, "latest": latest, "latest_entry": latestEntry}
	if query.known != nil {
		response["revision"] = revision
	}
	return response, nil
}

// Leave six of the API's ten SQL connections available for ingestion, current
// readings and health checks. A notification can make many viewers request the
// same history together, so share identical queries before borrowing a slot.
const maxConcurrentHistory = 4

var errHistoryBusy = errors.New("history capacity reached")

func (server Server) readHistory(r *http.Request, read func(context.Context) (map[string]any, error)) (map[string]any, error) {
	key := r.URL.Path + "?" + r.URL.Query().Encode()
	result, err, _ := server.historyFlights.Do(key, func() (any, error) {
		// A browser navigating away cannot cancel the query shared by others.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
		defer cancel()
		cacheEnabled := r.URL.Query().Get("cache") == "1" && len(key) <= 8192
		var generation uint64
		if cacheEnabled {
			value, version, found := server.historyResponses.get(key)
			if found {
				return value, nil
			}
			generation = version
		}
		select {
		case server.historyWaiting <- struct{}{}:
			defer func() { <-server.historyWaiting }()
		default:
			return nil, errHistoryBusy
		}
		select {
		case server.historySlots <- struct{}{}:
			defer func() { <-server.historySlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		value, err := read(ctx)
		if err == nil && cacheEnabled {
			if body, marshalErr := json.Marshal(value); marshalErr == nil {
				server.historyResponses.put(key, generation, value, len(body))
			}
		}
		return value, err
	})
	if err != nil {
		return nil, err
	}
	return result.(map[string]any), nil
}

func (server Server) history(w http.ResponseWriter, r *http.Request) {
	store, ok := server.Store.(MariaStore)
	if !ok {
		if storageBackend(server.Store) == "r2" {
			w.Header().Set("X-Yukimiru-History-Backend", "r2")
		}
		fail(w, http.StatusNotFound, "history unavailable for current storage backend")
		return
	}
	w.Header().Set("X-Yukimiru-History-Backend", "mariadb")
	w.Header().Set("X-Server-Time", server.Now().UTC().Format(time.RFC3339Nano))
	w.Header().Set("Access-Control-Expose-Headers", "X-Server-Time")
	current := requestedSelection(r)
	if err := ValidateSelection(current.device, current.source); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	query, err := parseHistoryQuery(r.URL.Query(), current)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := server.readHistory(r, func(ctx context.Context) (map[string]any, error) {
		reader := newHistoryReader(ctx, store, server.historyCache, current)
		return reader.response(ctx, query)
	})
	if err != nil {
		if errors.Is(err, errHistoryBusy) {
			w.Header().Set("Retry-After", "2")
			fail(w, http.StatusTooManyRequests, "history capacity reached")
			return
		}
		server.storageError(w, "history", err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}
