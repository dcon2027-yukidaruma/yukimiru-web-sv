package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type fakeR2 struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (f *fakeR2) PutObject(_ context.Context, input *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := aws.ToString(input.Key)
	if aws.ToString(input.IfNoneMatch) != "*" {
		return nil, errors.New("missing write precondition")
	}
	if _, exists := f.objects[key]; exists {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed"}
	}
	body, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	f.objects[key] = body
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeR2) GetObject(_ context.Context, input *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, ok := f.objects[aws.ToString(input.Key)]
	if !ok {
		return nil, errors.New("missing object")
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (f *fakeR2) ListObjectsV2(_ context.Context, input *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, aws.ToString(input.Prefix)) && key > aws.ToString(input.ContinuationToken) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	page := &s3.ListObjectsV2Output{}
	limit := min(len(keys), int(aws.ToInt32(input.MaxKeys)), 2)
	for _, key := range keys[:limit] {
		page.Contents = append(page.Contents, types.Object{Key: aws.String(key)})
	}
	if limit < len(keys) {
		page.IsTruncated = aws.Bool(true)
		page.NextContinuationToken = aws.String(keys[limit-1])
	}
	return page, nil
}

func newFakeStore() (*R2Store, *fakeR2) {
	fake := &fakeR2{objects: map[string][]byte{}}
	return &R2Store{client: fake, bucket: "readings", cache: map[string][]byte{}}, fake
}

func reading(at time.Time, source string) api.Sample {
	return api.Sample{DeviceID: "roof-01", Source: source, ObservedAt: at, Readings: map[string]api.Reading{"uart": {Status: "ok", Values: map[string]any{"distance_mm": float64(100)}}}}
}

func TestR2StoreHistoryAndConflict(t *testing.T) {
	ctx := t.Context()
	store, fake := newFakeStore()
	if store.StorageBackend() != "r2" {
		t.Fatal("missing R2 storage label")
	}
	if err := store.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	for _, offset := range []time.Duration{3, 0, 1, 2} {
		if err := store.Save(ctx, reading(now.Add(offset*time.Microsecond), api.SourceMeasured)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Save(ctx, reading(now, api.SourceSimulation)); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, reading(now, api.SourceMeasured)); err != nil {
		t.Fatal(err)
	}
	conflict := reading(now, api.SourceMeasured)
	conflict.Readings["uart"] = api.Reading{Status: "missing"}
	if err := store.Save(ctx, conflict); !errors.Is(err, api.ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	// Read with an empty process cache, as after a restart.
	store = &R2Store{client: fake, bucket: "readings", cache: map[string][]byte{}}
	history, err := store.History(ctx, "roof-01", api.SourceMeasured)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 4 {
		t.Fatalf("history length: %d", len(history))
	}
	for index, sample := range history {
		if !sample.ObservedAt.Equal(now.Add(time.Duration(index)*time.Microsecond)) || sample.Source != api.SourceMeasured {
			t.Fatalf("unexpected history: %+v", sample)
		}
	}
}

func TestMigrationCopiesAllRowsAndCanRetry(t *testing.T) {
	store, fake := newFakeStore()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	for range 2 {
		rows := sqlmock.NewRows([]string{"device_id", "source", "observed_at", "readings"})
		for _, source := range []string{api.SourceMeasured, api.SourceSimulation} {
			sample := reading(now, source)
			body, _ := json.Marshal(sample.Readings)
			rows.AddRow(sample.DeviceID, source, now, body)
		}
		mock.ExpectQuery("SELECT device_id, source, observed_at, readings FROM readings ORDER BY").WillReturnRows(rows)
		count, err := MigrateReadings(t.Context(), api.MariaStore{DB: db}, store)
		if err != nil || count != 2 {
			t.Fatalf("migration: count=%d error=%v", count, err)
		}
	}
	if len(fake.objects) != 2 {
		t.Fatalf("duplicate objects: %d", len(fake.objects))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
