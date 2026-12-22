package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

// Compare the actual signaling handler against a local SFU HTTP emulator.
// ICE gathering, DTLS establishment and the Cloudflare fan-out are modeled;
// the Go HTTP requests, reservations, throttling and frame encoding are real.
func TestSFUConnectionBurst(t *testing.T) {
	viewers := 32
	latency := 5 * time.Millisecond
	spread := 20 * time.Millisecond
	ice := 20 * time.Millisecond
	if value := os.Getenv("YUKIMIRU_TEST_VIEWERS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 10000 {
			t.Fatal("invalid viewer count")
		}
		viewers = n
		latency = 300 * time.Millisecond
		spread = 5 * time.Second
		ice = time.Second
	}
	optimized := os.Getenv("YUKIMIRU_SFU_OPTIMIZED") == "1"
	var requests, created, completed, rejected, errorsCount atomic.Int64
	var states sync.Map
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer fake-secret" {
			w.WriteHeader(401)
			return
		}
		time.Sleep(latency)
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(r.URL.Path, "/")
		if strings.HasSuffix(r.URL.Path, "/sessions/new") {
			id := strconv.FormatInt(created.Add(1), 10)
			states.Store(id, "new")
			_ = json.NewEncoder(w).Encode(map[string]string{"sessionId": id})
			return
		}
		session := parts[2]
		phase, ok := states.Load(session)
		if !ok {
			w.WriteHeader(404)
			return
		}
		var body string
		switch {
		case strings.HasSuffix(r.URL.Path, "/datachannels/establish") && phase == "new":
			states.Store(session, "offered")
			body = `{"sessionDescription":{"type":"offer","sdp":"mock"},"dataChannel":{"id":0}}`
		case strings.HasSuffix(r.URL.Path, "/renegotiate") && phase == "offered":
			states.Store(session, "answered")
			body = `{}`
		case strings.HasSuffix(r.URL.Path, "/datachannels/new") && phase == "answered":
			var selection struct {
				DataChannels []struct {
					SessionID  string `json:"sessionId"`
					Name       string `json:"dataChannelName"`
					WaitForAck bool   `json:"waitForAck"`
				} `json:"dataChannels"`
			}
			expectedName := "readings-measured"
			if optimized {
				expectedName = "readings-v2-measured"
			}
			if err := json.NewDecoder(r.Body).Decode(&selection); err != nil || len(selection.DataChannels) != 1 || selection.DataChannels[0].Name != expectedName || selection.DataChannels[0].SessionID != "published" || !selection.DataChannels[0].WaitForAck {
				w.WriteHeader(400)
				return
			}
			states.Store(session, "connected")
			completed.Add(1)
			body = `{"dataChannels":[{"id":4}]}`
		default:
			w.WriteHeader(409)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer mock.Close()
	rtc := NewRealtime("emulator", "fake-secret")
	rtc.base = mock.URL
	rtc.publisher = "published"
	gateway := httptest.NewServer(rtc)
	defer gateway.Close()
	const poolSize = 256
	transport := &http.Transport{MaxConnsPerHost: poolSize, MaxIdleConnsPerHost: poolSize, MaxIdleConns: poolSize}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	sleep := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	post := func(path, body string) (int, []byte, time.Duration) {
		req, err := http.NewRequestWithContext(ctx, "POST", gateway.URL+"/api/v1/realtime/"+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, 0
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, nil, 0
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return 0, nil, 0
		}
		retry, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		return res.StatusCode, data, time.Duration(retry) * time.Second
	}
	start := time.Now()
	ends := make([]time.Duration, viewers)
	var workers sync.WaitGroup
	for i := range viewers {
		workers.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(i)+1, 42))
			if !sleep(time.Duration(rng.Float64() * float64(spread))) {
				errorsCount.Add(1)
				return
			}
			var token string
			for failures := 0; token == ""; failures++ {
				path := "session"
				if optimized {
					path += "?protocol=2"
				}
				status, data, retry := post(path, `{"source":"measured"}`)
				if status == 200 {
					var offer struct{ Token string }
					if json.Unmarshal(data, &offer) == nil {
						token = offer.Token
					}
					if token != "" {
						break
					}
				}
				if status != 429 {
					errorsCount.Add(1)
					return
				}
				rejected.Add(1)
				delay := min(30*time.Second, 5*time.Second*time.Duration(1<<min(failures, 3)))
				jitter := delay
				if optimized {
					delay = max(retry, min(8*time.Second, 2*time.Second*time.Duration(1<<min(failures, 2))))
					jitter = 5 * time.Second
				}
				if !sleep(delay + time.Duration(rng.Float64()*float64(jitter))) {
					errorsCount.Add(1)
					return
				}
			}
			if !sleep(ice) {
				errorsCount.Add(1)
				return
			}
			complete := func(path, body string) bool {
				for {
					status, _, _ := post(path, body)
					if status == 200 {
						return true
					}
					if status != 429 || !optimized {
						return false
					}
					rejected.Add(1)
					if !sleep(2*time.Second + time.Duration(rng.Float64()*1.5*float64(time.Second))) {
						return false
					}
				}
			}
			if !complete("answer", fmt.Sprintf(`{"token":%q,"sessionDescription":{"type":"answer","sdp":"mock"}}`, token)) || !sleep(ice/2) || !complete("channel", fmt.Sprintf(`{"token":%q}`, token)) {
				errorsCount.Add(1)
				return
			}
			ends[i] = time.Since(start)
		})
	}
	workers.Wait()
	if errorsCount.Load() != 0 || completed.Load() != int64(viewers) {
		t.Fatalf("connections=%d/%d failed=%d SFU requests=%d busy=%d", completed.Load(), viewers, errorsCount.Load(), requests.Load(), rejected.Load())
	}
	sort.Slice(ends, func(i, j int) bool { return ends[i] < ends[j] })
	t.Logf("viewers=%d optimized=%v elapsed=%s p95=%s SFU_requests=%d capacity_responses=%d", viewers, optimized, ends[len(ends)-1], ends[(95*len(ends)-1)/100], requests.Load(), rejected.Load())
	if len(rtc.pending) != 0 {
		t.Fatalf("%d orphaned reservations", len(rtc.pending))
	}
	// Publish an emulator observation after all virtual viewers are subscribed.
	readings := map[string]api.Reading{"am2302": {Status: "ok", Values: map[string]any{"temperature_c": 18.4, "humidity_percent": 70.2}}}
	if fixture := os.Getenv("YUKIMIRU_TEST_READINGS"); fixture != "" {
		data, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		var sample struct {
			Readings map[string]api.Reading `json:"readings"`
		}
		if err = json.Unmarshal(data, &sample); err != nil || len(sample.Readings) == 0 {
			t.Fatal("invalid fixture")
		}
		readings = sample.Readings
	}
	route := "measured"
	if optimized {
		route = "v2-measured"
	}
	var frames []routedFrame
	rtc.channels = newPublisherChannels(func(_ context.Context, name string) (realtimeChannel, error) {
		return recordingChannel{name, &frames}, nil
	})
	if err := rtc.channels.ensure(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sample := api.Sample{DeviceID: "roof-01", Source: api.SourceMeasured, ObservedAt: now, Readings: readings}
	metadata := make([]api.Candidate, 7)
	for i := range metadata {
		metadata[i] = api.Candidate{Date: now.AddDate(0, 0, i).Format("2006-01-02"), Status: "unavailable", Source: "none", Reason: "校正済み屋根雪データが取得できていないため、判定できません。", Uncertainty: "降雪・屋根雪の状態や作業の安全性は評価できていません。"}
	}
	sensors := map[string]string{}
	for key := range readings {
		sensors[key] = "ok"
	}
	rtc.Publish(api.Dashboard{DeviceID: sample.DeviceID, Source: sample.Source, Latest: &sample, History: []api.Sample{}, ServerTime: now, SensorStates: sensors, Candidates: metadata})
	select {
	case frame := <-rtc.updates:
		if frame.source != route {
			t.Fatalf("unexpected publication route: %s", frame.source)
		}
		t.Logf("publication_bytes=%d modeled_fanout_bytes=%d", len(frame.message), len(frame.message)*viewers)
	case <-time.After(time.Second):
		t.Fatal("missing publication")
	}
}

func TestOptimizedSFUConnectionBurst(t *testing.T) {
	t.Setenv("YUKIMIRU_SFU_OPTIMIZED", "1")
	TestSFUConnectionBurst(t)
}
