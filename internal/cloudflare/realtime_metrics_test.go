package cloudflare

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type deliverySinkFunc func(string, int64, []string, float64) error

func (f deliverySinkFunc) Count(name string, value int64, tags []string, rate float64) error {
	return f(name, value, tags, rate)
}

type deliveryChannel struct {
	buffered uint64
	err      error
	attempts []string
}

func (c *deliveryChannel) BufferedAmount() uint64 { return c.buffered }

func (c *deliveryChannel) SendText(message string) error {
	c.attempts = append(c.attempts, message)
	return c.err
}

func TestRealtimeDeliveryMetrics(t *testing.T) {
	rtc := NewRealtime("app", "secret")
	rtc.updates = make(chan publication, 2)
	sample := reading(time.Now(), api.SourceMeasured)
	update := api.Dashboard{DeviceID: sample.DeviceID, Source: sample.Source, Latest: &sample}
	rtc.Publish(update)
	rtc.publisher = "connected"
	for range 3 {
		rtc.Publish(update)
	}
	if len(rtc.updates) != 2 {
		t.Fatalf("queued %d updates", len(rtc.updates))
	}
	rtc.discardQueued()
	if len(rtc.updates) != 0 {
		t.Fatal("old updates survived reconnection")
	}

	// A refresh is still a successful notification when the channel accepts it.
	rtc.Publish(update)
	update.SensorStates = map[string]string{"sensor": strings.Repeat("x", 16<<10)}
	rtc.Publish(update)
	if len(rtc.updates) != 2 {
		t.Fatalf("expected a sample and a refresh, got %d messages", len(rtc.updates))
	}
	c := &deliveryChannel{buffered: 1 << 20}
	for range 2 {
		if err := rtc.sendPublication(c, (<-rtc.updates).message); err != nil {
			t.Fatal(err)
		}
	}
	c.buffered++
	if err := rtc.sendPublication(c, "over limit"); err != nil {
		t.Fatal(err)
	}
	c.buffered = 0
	c.err = errors.New("private send error")
	if err := rtc.sendPublication(c, "failed"); err != c.err {
		t.Fatalf("send error = %v", err)
	}
	if err := rtc.sendPublication(nil, "no channel"); err != nil {
		t.Fatal(err)
	}
	if len(c.attempts) != 3 || !strings.Contains(c.attempts[0], sample.DeviceID) || !slices.Equal(c.attempts[1:], []string{"refresh", "failed"}) {
		t.Fatalf("send attempts = %v", c.attempts)
	}

	got := make(map[string]int64)
	sink := deliverySinkFunc(func(name string, value int64, tags []string, rate float64) error {
		if name != "realtime.publications" || rate != 1 || value <= 0 {
			t.Errorf("unexpected metric %s %d @ %g", name, value, rate)
		}
		got[strings.Join(tags, ",")] += value
		return nil
	})
	rtc.deliveries.flush(sink)
	rtc.deliveries.flush(sink)
	want := map[string]int64{
		"result:sent":                         2,
		"result:failed,reason:send_error":     1,
		"result:skipped,reason:not_connected": 1,
		"result:skipped,reason:no_channel":    1,
		"result:skipped,reason:queue_full":    1,
		"result:skipped,reason:stale_queue":   2,
		"result:skipped,reason:backpressure":  1,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("delivery counts = %v, want %v", got, want)
	}
}

func TestRealtimeIngestWithBlockedMetricsAndFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rtc := NewRealtime("app", "secret")
		rtc.publisher = "connected"
		rtc.updates = make(chan publication, 1)
		rtc.updates <- publication{}
		rtc.Publish(api.Dashboard{DeviceID: "roof-01", Source: api.SourceMeasured})

		unblock := make(chan struct{})
		var attempts []int64
		stop := rtc.StartDeliveryMetrics(deliverySinkFunc(func(_ string, count int64, tags []string, _ float64) error {
			if !slices.Contains(tags, "reason:queue_full") {
				t.Errorf("unexpected tags %v", tags)
			}
			attempts = append(attempts, count)
			if len(attempts) == 1 {
				<-unblock
				return errors.New("metrics unavailable")
			}
			return nil
		}))
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(attempts) != 1 {
			t.Errorf("expected one pending metric, got %v", attempts)
		}

		store, _ := newFakeStore()
		handler := api.Server{Store: store, Realtime: rtc, Now: time.Now}.Handler()
		sample := reading(time.Now(), api.SourceMeasured)
		body, _ := json.Marshal(sample)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/readings", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Errorf("ingest returned %d: %s", response.Code, response.Body)
		}
		history, err := store.History(t.Context(), sample.DeviceID, sample.Source)
		if err != nil || len(history) != 1 {
			t.Errorf("saved %d samples, error %v", len(history), err)
		}
		close(unblock)
		stop()
		if !slices.Equal(attempts, []int64{1, 2}) {
			t.Fatalf("expected final flush to include failed and new counts, got %v", attempts)
		}
	})
}
