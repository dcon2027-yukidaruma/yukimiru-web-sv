package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The default is small enough for CI. The optional load run uses actual
// loopback HTTP streaming connections, with no production resources.
func TestUnitSnapshotStreamLoad(t *testing.T) {
	viewers := 32
	if value := os.Getenv("YUKIMIRU_TEST_VIEWERS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 10000 {
			t.Fatal("invalid viewer count")
		}
		viewers = parsed
	}
	readings := map[string]Reading{"am2302": {Status: "ok", Values: map[string]any{"temperature_c": 18.4, "humidity_percent": 70.2}}}
	if fixture := os.Getenv("YUKIMIRU_TEST_READINGS"); fixture != "" {
		data, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		var sample struct {
			Readings map[string]Reading `json:"readings"`
		}
		if err := json.Unmarshal(data, &sample); err != nil || len(sample.Readings) == 0 {
			t.Fatalf("invalid emulator readings: %v", err)
		}
		readings = sample.Readings
	}
	for _, snapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", snapshot), func(t *testing.T) {
			store := &burstStore{}
			server := httptest.NewServer(apiServer(store, nil).Handler())
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			transport := &http.Transport{MaxIdleConns: 32, MaxIdleConnsPerHost: 32}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}
			type listener struct {
				reader *bufio.Reader
				body   io.ReadCloser
			}
			listeners := make([]listener, viewers)
			defer func() {
				for _, l := range listeners {
					if l.body != nil {
						_ = l.body.Close()
					}
				}
			}()
			path := "/api/v1/events?device_id=roof-01&source=measured"
			if snapshot {
				path += "&format=snapshot"
			}
			start := time.Now()
			var connections sync.WaitGroup
			slots := make(chan struct{}, 16)
			for i := range viewers {
				slots <- struct{}{}
				connections.Go(func() {
					defer func() { <-slots }()
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
					if err != nil {
						t.Error(err)
						return
					}
					res, err := client.Do(req)
					if err != nil {
						t.Error(err)
						return
					}
					l := listener{bufio.NewReader(res.Body), res.Body}
					listeners[i] = l
					initial, err := readEvent(l.reader)
					if res.StatusCode != 200 || err != nil || (!snapshot && initial != refreshMessage) || (snapshot && initial != ": connected\n\n") {
						t.Errorf("initial stream: status=%d frame=%q err=%v", res.StatusCode, initial, err)
					}
				})
			}
			connections.Wait()
			if t.Failed() {
				return
			}
			connected := time.Since(start)
			// Clients are all connected before the single emulated observation arrives.
			var receiving sync.WaitGroup
			for _, l := range listeners {
				receiving.Go(func() {
					for {
						event, err := readEvent(l.reader)
						if err != nil {
							t.Error(err)
							return
						}
						if event == heartbeatMessage {
							continue
						}
						if snapshot {
							var update Dashboard
							body := strings.TrimSuffix(strings.TrimPrefix(event, "data: "), "\n\n")
							if err := json.Unmarshal([]byte(body), &update); err != nil || update.Latest == nil || update.Latest.DeviceID != "roof-01" || !update.Latest.ObservedAt.Equal(testNow) {
								t.Errorf("invalid snapshot: %v", err)
							}
						} else if event != refreshMessage {
							t.Errorf("invalid refresh: %q", event)
						}
						return
					}
				})
			}
			sample := Sample{DeviceID: "roof-01", Source: SourceMeasured, ObservedAt: testNow, Readings: readings}
			payload, err := json.Marshal(sample)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/readings", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer secret")
			deliveryStart := time.Now()
			response, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != 200 {
				t.Fatalf("ingestion HTTP %d", response.StatusCode)
			}
			receiving.Wait()
			delivery := time.Since(deliveryStart)
			var refreshes atomic.Int32
			followUpStart := time.Now()
			if !snapshot {
				// The old refresh frame requires one HTTP read per interested viewer.
				// Pool those HTTP requests separately while all SSE streams remain open.
				readTransport := &http.Transport{MaxConnsPerHost: 128, MaxIdleConnsPerHost: 128, MaxIdleConns: 128}
				defer readTransport.CloseIdleConnections()
				readClient := &http.Client{Transport: readTransport}
				var reads sync.WaitGroup
				for range viewers {
					reads.Go(func() {
						req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/dashboard?device_id=roof-01&source=measured&history=0", nil)
						if err != nil {
							t.Error(err)
							return
						}
						response, err := readClient.Do(req)
						if err != nil {
							t.Error(err)
							return
						}
						_, err = io.Copy(io.Discard, response.Body)
						_ = response.Body.Close()
						if err != nil || response.StatusCode != 200 {
							t.Errorf("dashboard follow-up HTTP %d: %v", response.StatusCode, err)
							return
						}
						refreshes.Add(1)
					})
				}
				reads.Wait()
			}
			t.Logf("viewers=%d connection=%s delivery=%s follow_up_dashboard_requests=%d store_reads=%d follow_up_duration=%s", viewers, connected, delivery, refreshes.Load(), store.calls.Load(), time.Since(followUpStart))
		})
	}
}
