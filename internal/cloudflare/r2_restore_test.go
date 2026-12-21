package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type restoreMemory struct {
	mu   sync.Mutex
	rows map[string]string
}

func (store *restoreMemory) Save(_ context.Context, sample api.Sample) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	key := objectKey(sample)
	data, err := json.Marshal(sample)
	if err != nil {
		return err
	}
	if previous, ok := store.rows[key]; ok && previous != string(data) {
		return api.ErrConflict
	}
	store.rows[key] = string(data)
	return nil
}
func TestRestoreReadingsCopiesAllSelectionsAndRejectsConflicts(t *testing.T) {
	store, fake := newFakeStore()
	target := &restoreMemory{rows: map[string]string{}}
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for i := range 5 {
		sample := reading(at.Add(time.Duration(i)*time.Microsecond), api.SourceMeasured)
		if err := store.Save(t.Context(), sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Save(t.Context(), reading(at, api.SourceSimulation)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		counts, err := RestoreReadings(t.Context(), store, target)
		if err != nil {
			t.Fatal(err)
		}
		if counts[prefix("roof-01", api.SourceMeasured)].Rows != 5 || counts[prefix("roof-01", api.SourceSimulation)].Rows != 1 || len(target.rows) != 6 {
			t.Fatal(counts)
		}
	}
	key := objectKey(reading(at, api.SourceMeasured))
	target.rows[key] = "different"
	if _, err := RestoreReadings(t.Context(), store, target); !errors.Is(err, api.ErrConflict) {
		t.Fatal(err)
	}
	if target.rows[key] != "different" {
		t.Fatal("overwrote existing data")
	}
	target.rows[key] = string(fake.objects[key])
	fake.objects[key] = []byte("invalid")
	if _, err := RestoreReadings(t.Context(), store, target); err == nil {
		t.Fatal("malformed sample accepted")
	}
	fake.objects[key] = fake.objects[objectKey(reading(at, api.SourceSimulation))]
	if _, err := RestoreReadings(t.Context(), store, target); err == nil {
		t.Fatal("unrelated sample accepted")
	}
}
