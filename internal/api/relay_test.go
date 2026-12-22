package api

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type relayRealtime chan Dashboard

func (relayRealtime) ServeHTTP(http.ResponseWriter, *http.Request) {}
func (rtc relayRealtime) Publish(update Dashboard)                 { rtc <- update }

func relayContract(t *testing.T, options *redis.Options, restart func()) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	store := &memoryStore{samples: make(map[string]Sample)}
	client := redis.NewClient(options)
	t.Cleanup(func() { client.Close() })
	channel := newReadingRelay(client).channel
	waitSubscribers := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			n, err := client.PubSubNumSub(t.Context(), channel).Result()
			if err == nil && n[channel] == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("Redis subscribers %v, want %d: %v", n, want, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	replica := func() (*httptest.Server, relayRealtime) {
		conn := redis.NewClient(options)
		t.Cleanup(func() { conn.Close() })
		api := apiServer(store, nil)
		rtc := make(relayRealtime, 16)
		api.Realtime = rtc
		api.StreamDone = ctx.Done()
		server := httptest.NewServer(api.HandlerWithRedis(ctx, conn))
		t.Cleanup(server.Close)
		return server, rtc
	}
	a, rtcA := replica()
	b, rtcB := replica()
	waitSubscribers(2)

	connect := func(server *httptest.Server) (*bufio.Reader, func()) {
		t.Helper()
		resp, err := server.Client().Get(server.URL + "/api/v1/events?device_id=roof-a&source=measured")
		if err != nil {
			t.Fatal(err)
		}
		closeBody := func() { resp.Body.Close() }
		t.Cleanup(closeBody)
		reader := bufio.NewReader(resp.Body)
		assertEvent(t, pendingEvent(reader))
		return reader, closeBody
	}
	readerA, disconnect := connect(a)
	readerB, _ := connect(b)
	post := func(server *httptest.Server, device, source string, at time.Time) {
		t.Helper()
		body := newSample(device, source, at, map[string]Reading{"uart": {Status: "ok", Values: map[string]any{"distance_mm": 150}}})
		expect(t, server.Client().Do, "POST", server.URL+"/api/v1/readings", "Bearer secret", "application/json", body, 200)
	}
	checkRealtime := func(device, source string, at time.Time) {
		t.Helper()
		for _, rtc := range []relayRealtime{rtcA, rtcB} {
			select {
			case update := <-rtc:
				if update.DeviceID != device || update.Source != source || update.Latest == nil || !update.Latest.ObservedAt.Equal(at) ||
					update.Latest.Readings["uart"].Values["distance_mm"] != float64(150) || update.SensorStates["uart"] != "uncalibrated" || len(update.Candidates) != 7 {
					t.Fatalf("unexpected WebRTC update %+v", update)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("missed WebRTC update")
			}
		}
	}
	post(b, "roof-a", SourceMeasured, testNow)
	assertEvent(t, pendingEvent(readerA))
	assertEvent(t, pendingEvent(readerB))
	checkRealtime("roof-a", SourceMeasured, testNow)

	// Retries on either replica, malformed messages and other selections must
	// not cause extra refreshes. WebRTC retains each selection in its payload.
	nextA, nextB := pendingEvent(readerA), pendingEvent(readerB)
	post(b, "roof-a", SourceMeasured, testNow)
	post(a, "roof-a", SourceMeasured, testNow)
	for _, body := range []string{"{", `{"origin":"broken","sample":{}}`} {
		if err := client.Publish(ctx, channel, body).Err(); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []selection{{"roof-b", SourceMeasured}, {"roof-a", SourceSimulation}} {
		post(b, target.device, target.source, testNow)
		checkRealtime(target.device, target.source, testNow)
	}
	select {
	case <-nextA:
		t.Fatal("extra remote SSE refresh")
	case <-nextB:
		t.Fatal("extra local SSE refresh")
	case <-time.After(50 * time.Millisecond):
	}

	disconnect()
	if restart != nil {
		restart()
		waitSubscribers(2)
	}
	readerA, _ = connect(a)
	later := testNow.Add(time.Second)
	post(b, "roof-a", SourceMeasured, later)
	assertEvent(t, pendingEvent(readerA))
	assertEvent(t, nextB)
	checkRealtime("roof-a", SourceMeasured, later)
	stop()
	waitSubscribers(0)
}

func TestUnitReadingRelay(t *testing.T) {
	broker := miniredis.RunT(t)
	relayContract(t, &redis.Options{Addr: broker.Addr()}, func() {
		broker.Close()
		if err := broker.Restart(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUnitReadingRelayUnavailable(t *testing.T) {
	broker := miniredis.RunT(t)
	broker.SetError("ERR unavailable")
	client := redis.NewClient(&redis.Options{Addr: broker.Addr()})
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &memoryStore{samples: make(map[string]Sample)}
	server := apiServer(store, nil)
	rtc := make(relayRealtime, 1)
	server.Realtime = rtc
	body := newSample("roof-a", SourceMeasured, testNow, map[string]Reading{})
	send := recorderExchange(server.HandlerWithRedis(ctx, client))
	expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", body, 200)
	if len(rtc) != 1 || dashboardFor(t, send, "roof-a", SourceMeasured).Latest == nil {
		t.Fatal("Redis failure interfered with persistence or local delivery")
	}
}

func TestUnitReadingRelayAfterSave(t *testing.T) {
	// Leave the publisher offline so the queue cannot drain.
	store := &memoryStore{samples: make(map[string]Sample), err: errors.New("offline")}
	rtc := make(relayRealtime, 2)
	relay := &readingRelay{outbound: make(chan Sample, 1), seen: make(map[observation]struct{})}
	server := apiServer(store, nil)
	server.Realtime, server.relay = rtc, relay
	send := recorderExchange(server.Handler())
	post := func(at time.Time, status int) {
		t.Helper()
		body := newSample("roof-a", SourceMeasured, at, map[string]Reading{})
		expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", body, status)
	}
	post(testNow, 503)
	if len(relay.outbound) != 0 || len(rtc) != 0 {
		t.Fatal("failed save emitted an update")
	}
	store.err = nil
	post(testNow, 200)
	post(testNow.Add(time.Second), 200)
	if len(store.samples) != 2 || len(rtc) != 2 || len(relay.outbound) != 1 || !(<-relay.outbound).ObservedAt.Equal(testNow) {
		t.Fatal("a full Redis queue prevented a save or local notification")
	}
}

func TestIntegrationReadingRelay(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "integration" {
		t.Skip("run make test-integration")
	}
	redisRelayContract(t)
}

func TestE2EReadingRelay(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "e2e" {
		t.Skip("run make test-e2e")
	}
	redisRelayContract(t)
}

func redisRelayContract(t *testing.T) {
	t.Helper()
	options, err := redis.ParseURL(os.Getenv("REDIS_URL"))
	if err != nil {
		t.Fatal(err)
	}
	relayContract(t, options, nil)
}

// The gateway owns the same event subscription while the serving API is
// replaced. Both API versions publish through the broker.
func TestUnitSeparatedRealtimeService(t *testing.T) {
	broker := miniredis.RunT(t)
	options := &redis.Options{Addr: broker.Addr()}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	store := &memoryStore{samples: make(map[string]Sample)}
	gatewayClient := redis.NewClient(options)
	defer gatewayClient.Close()
	rtc := make(relayRealtime, 4)
	gatewayAPI := apiServer(nil, nil)
	gatewayAPI.Mode, gatewayAPI.Realtime = ServiceRealtime, rtc
	gatewayAPI.StreamDone = ctx.Done()
	gateway := httptest.NewServer(gatewayAPI.HandlerWithRedis(ctx, gatewayClient))
	defer gateway.Close()
	// Readiness must include the Redis subscription, even without a DB.
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := gateway.Client().Get(gateway.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode == 200 {
			if response.Header.Get(RealtimeServiceHeader) != "realtime" {
				t.Fatal("missing gateway marker")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway never became ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	response, err := gateway.Client().Get(gateway.URL + "/api/v1/events?device_id=roof-a&source=measured")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	assertEvent(t, pendingEvent(reader))
	expect(t, gateway.Client().Do, "GET", gateway.URL+"/api/v1/dashboard", "", "", "", 404)
	expect(t, gateway.Client().Do, "POST", gateway.URL+"/api/v1/readings", "", "", "", 404)

	for _, observed := range []time.Time{testNow, testNow.Add(time.Second)} {
		// Start and retire an API process without touching the gateway or its
		// already-open SSE response.
		apiClient := redis.NewClient(options)
		apiContext, retire := context.WithCancel(ctx)
		instance := apiServer(store, nil)
		instance.Mode = ServiceAPI
		httpAPI := httptest.NewServer(instance.HandlerWithRedis(apiContext, apiClient))
		expect(t, httpAPI.Client().Do, "GET", httpAPI.URL+"/api/v1/events", "", "", "", 404)
		expect(t, httpAPI.Client().Do, "POST", httpAPI.URL+"/api/v1/realtime/session", "", "", "", 404)
		body := newSample("roof-a", SourceMeasured, observed, map[string]Reading{})
		expect(t, httpAPI.Client().Do, "POST", httpAPI.URL+"/api/v1/readings", "Bearer secret", "application/json", body, 200)
		assertEvent(t, pendingEvent(reader))
		select {
		case update := <-rtc:
			if update.Latest == nil || !update.Latest.ObservedAt.Equal(observed) {
				t.Fatalf("unexpected gateway publication: %+v", update)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("gateway did not receive the API publication")
		}
		httpAPI.Close()
		retire()
		apiClient.Close()
	}
}
