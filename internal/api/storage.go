package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/redis/go-redis/v9"
)

const historyLimit = 1000

var ErrConflict = errors.New("a different sample already exists for that observation time")

type Store interface {
	Save(context.Context, Sample) error
	History(context.Context, string, string) ([]Sample, error)
	Ping(context.Context) error
}

// LatestStore returns at most one sample, selected by observation time.
type LatestStore interface {
	Latest(context.Context, string, string) ([]Sample, error)
}

func readRecentSamples(ctx context.Context, store Store, current selection, latestOnly bool) ([]Sample, error) {
	if latest, ok := store.(LatestStore); latestOnly && ok {
		return latest.Latest(ctx, current.device, current.source)
	}
	return store.History(ctx, current.device, current.source)
}

type MariaStore struct{ DB *sql.DB }

func (store MariaStore) Save(ctx context.Context, sample Sample) error {
	body, err := json.Marshal(sample.Readings)
	if err != nil {
		return err
	}
	// The primary key and no-op duplicate update handle concurrent retries.
	_, err = store.DB.ExecContext(ctx, "INSERT INTO readings (device_id, source, observed_at, readings) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE readings = readings", sample.DeviceID, sample.Source, sample.ObservedAt, body)
	if err != nil {
		return err
	}
	var stored []byte
	err = store.DB.QueryRowContext(ctx, "SELECT readings FROM readings WHERE device_id = ? AND source = ? AND observed_at = ?", sample.DeviceID, sample.Source, sample.ObservedAt).Scan(&stored)
	if err != nil {
		return err
	}
	var decoded map[string]Reading
	if err := json.Unmarshal(stored, &decoded); err != nil {
		return err
	}
	normalized, err := json.Marshal(decoded)
	if err != nil {
		return err
	}
	if !bytes.Equal(body, normalized) {
		return ErrConflict
	}
	return nil
}

func (store MariaStore) History(ctx context.Context, device, source string) ([]Sample, error) {
	return store.recent(ctx, device, source, historyLimit)
}

func (store MariaStore) Latest(ctx context.Context, device, source string) ([]Sample, error) {
	return store.recent(ctx, device, source, 1)
}

func (store MariaStore) recent(ctx context.Context, device, source string, limit int) ([]Sample, error) {
	rows, err := store.DB.QueryContext(ctx, "SELECT observed_at, readings FROM readings WHERE device_id = ? AND source = ? ORDER BY observed_at DESC LIMIT ?", device, source, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []Sample{}
	for rows.Next() {
		sample := Sample{DeviceID: device, Source: source}
		var body []byte
		if err := rows.Scan(&sample.ObservedAt, &body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &sample.Readings); err != nil {
			return nil, err
		}
		sample.ObservedAt = sample.ObservedAt.UTC()
		samples = append(samples, sample)
	}
	slices.Reverse(samples)
	return samples, rows.Err()
}

func (store MariaStore) Ping(ctx context.Context) error {
	return store.DB.PingContext(ctx)
}

type CandidateCache interface {
	Get(context.Context, string) ([]Candidate, error)
	Set(context.Context, string, []Candidate) error
}

type RedisCache struct{ Client *redis.Client }

func (cache RedisCache) Get(ctx context.Context, key string) ([]Candidate, error) {
	data, err := cache.Client.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var result []Candidate
	err = json.Unmarshal(data, &result)
	return result, err
}

func (cache RedisCache) Set(ctx context.Context, key string, value []Candidate) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return cache.Client.Set(ctx, key, data, 15*time.Minute).Err()
}

func cachedCandidates(ctx context.Context, cache CandidateCache, dashboard Dashboard, now time.Time) []Candidate {
	if cache == nil {
		return candidates(dashboard, now)
	}
	// Derived candidates depend on source, local calendar day, freshness and
	// the availability of temperature/humidity. Sensor history always uses SQL.
	key := fmt.Sprintf("yukimiru:candidates:v2:%s:%s:%t:%s", dashboard.Source, now.In(jst).Format("2006-01-02"), dashboard.Stale, dashboard.SensorStates["am2302"])
	if result, err := cache.Get(ctx, key); err == nil && len(result) == 7 {
		return result
	}
	result := candidates(dashboard, now)
	_ = cache.Set(ctx, key, result)
	return result
}
