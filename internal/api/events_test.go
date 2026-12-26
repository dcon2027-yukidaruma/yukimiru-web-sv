package api

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUnitEventHub(t *testing.T) {
	hub := newEventHub()
	measured := selection{"roof-01", SourceMeasured}
	simulation := selection{"roof-01", SourceSimulation}
	first, unsubscribe := hub.subscribe(measured)
	second, unsubscribeSecond := hub.subscribe(measured)
	other, unsubscribeOther := hub.subscribe(simulation)
	defer unsubscribeOther()
	for range 100 {
		hub.notify(measured)
	}
	for _, subscriber := range []<-chan struct{}{first, second} {
		select {
		case <-subscriber:
		default:
			t.Fatal("subscriber missed notification")
		}
		select {
		case <-subscriber:
			t.Fatal("duplicate notifications were not coalesced")
		default:
		}
	}
	select {
	case <-other:
		t.Fatal("simulation received measured notification")
	default:
	}
	unsubscribe()
	hub.notify(measured)
	select {
	case <-first:
		t.Fatal("unsubscribed listener received notification")
	default:
	}
	unsubscribeSecond()
	if _, found := hub.subscribers[measured]; found {
		t.Fatal("last subscription was not removed")
	}
}

type streamWriter struct {
	*httptest.ResponseRecorder
	messages chan string
}

func (writer streamWriter) Write(data []byte) (int, error) {
	n, err := writer.ResponseRecorder.Write(data)
	writer.messages <- string(data)
	return n, err
}

func (writer streamWriter) WriteString(data string) (int, error) {
	return writer.Write([]byte(data))
}

func takeMessage(t *testing.T, messages <-chan string) string {
	t.Helper()
	select {
	case message := <-messages:
		return message
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event")
		return ""
	}
}

func TestUnitEventStream(t *testing.T) {
	request := httptest.NewRequest("GET", "/api/v1/events", nil)
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	request = request.WithContext(ctx)
	writer := streamWriter{httptest.NewRecorder(), make(chan string, 32)}
	updates := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		Server{}.streamEvents(writer, request, updates, 10*time.Millisecond, 30*time.Millisecond)
		close(done)
	}()
	if got := takeMessage(t, writer.messages); got != refreshMessage {
		t.Fatal(got)
	}
	updates <- struct{}{}
	seenHeartbeat, refreshes := false, 0
	timeout := time.After(time.Second)
	for !seenHeartbeat || refreshes < 2 {
		select {
		case message := <-writer.messages:
			switch message {
			case heartbeatMessage:
				seenHeartbeat = true
			case refreshMessage:
				refreshes++
			default:
				t.Fatal(message)
			}
		case <-timeout:
			t.Fatal("stream did not send heartbeat, ingestion, and periodic refresh")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream did not stop after cancellation")
	}
}

func TestUnitEventsHandler(t *testing.T) {
	store := &memoryStore{samples: map[string]Sample{}}
	server := apiServer(store, nil)
	shutdown := make(chan struct{})
	server.StreamDone = shutdown
	handler := server.Handler()
	send := recorderExchange(handler)
	expect(t, send, "GET", "/api/v1/events?source=unknown", "", "", "", 400)
	_, header := expect(t, send, "HEAD", "/api/v1/events", "", "", "", 200)
	if header.Get("Content-Type") != "text/event-stream; charset=utf-8" {
		t.Fatal(header)
	}
	writer := streamWriter{httptest.NewRecorder(), make(chan string, 8)}
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(writer, httptest.NewRequest("GET", "/api/v1/events", nil))
		close(done)
	}()
	if takeMessage(t, writer.messages) != refreshMessage {
		t.Fatal("missing initial event")
	}
	body := newSample(DefaultDevice, SourceSimulation, testNow, map[string]Reading{})
	expect(t, send, "POST", "/api/v1/readings", "Bearer secret", "application/json", body, 200)
	if takeMessage(t, writer.messages) != refreshMessage {
		t.Fatal("missing update event")
	}
	close(shutdown)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream blocked graceful shutdown")
	}
}

func readEvent(reader *bufio.Reader) (string, error) {
	var message strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		message.WriteString(line)
		if line == "\n" {
			return message.String(), nil
		}
	}
}

type eventResult struct {
	message string
	err     error
}

func pendingEvent(reader *bufio.Reader) <-chan eventResult {
	result := make(chan eventResult, 1)
	go func() {
		message, err := readEvent(reader)
		result <- eventResult{message, err}
	}()
	return result
}

func assertEvent(t *testing.T, result <-chan eventResult) {
	t.Helper()
	select {
	case event := <-result:
		if event.err != nil || event.message != refreshMessage {
			t.Fatalf("unexpected event: %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not receive refresh")
	}
}

func eventHTTPContract(t *testing.T, store Store, cache CandidateCache, device string) {
	t.Helper()
	serverAPI := apiServer(store, cache)
	handler := serverAPI.Handler()
	server := httptest.NewUnstartedServer(handler)
	// SSE must continue past the normal HTTP response write deadline.
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()
	// Keep the artificial streaming deadline off writes to the test database.
	ingest := httptest.NewServer(handler)
	defer ingest.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	connect := func(device, source string) *bufio.Reader {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/v1/events?device_id="+device+"&source="+source, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Origin", "https://yukimiru.iy0306.com")
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" || response.Header.Get("Cache-Control") != "no-store, no-transform" || response.Header.Get("Access-Control-Allow-Origin") != "https://yukimiru.iy0306.com" {
			t.Fatal(response.StatusCode, response.Header)
		}
		reader := bufio.NewReader(response.Body)
		assertEvent(t, pendingEvent(reader))
		return reader
	}
	simulation := connect(device, SourceSimulation)
	second := connect(device, SourceSimulation)
	measured := connect(device, SourceMeasured)
	other := connect(device+"-other", SourceSimulation)
	onSimulation, onSecond, onMeasured := pendingEvent(simulation), pendingEvent(second), pendingEvent(measured)
	onOther := pendingEvent(other)
	post := func(source string, body string, status int) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, "POST", ingest.URL+"/api/v1/readings", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer secret")
		request.Header.Set("Content-Type", "application/json")
		response, err := ingest.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		if response.StatusCode != status {
			t.Fatalf("%s post status %d want %d", source, response.StatusCode, status)
		}
	}

	// Rejecting a request does not notify the stream. Waiting also verifies
	// subsequent streaming writes pass the configured normal WriteTimeout.
	post(SourceSimulation, "{}", 400)
	select {
	case event := <-onSimulation:
		t.Fatalf("rejected ingestion updated stream: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	post(SourceSimulation, newSample(device, SourceSimulation, testNow, map[string]Reading{"am2302": {Status: "ok", Values: map[string]any{"temperature_c": 5, "humidity_percent": 80}}}), 200)
	assertEvent(t, onSimulation)
	assertEvent(t, onSecond)
	select {
	case event := <-onMeasured:
		t.Fatalf("measured stream received simulation event: %+v", event)
	case event := <-onOther:
		t.Fatalf("another device received simulation event: %+v", event)
	case <-time.After(50 * time.Millisecond):
	}
	post(SourceMeasured, newSample(device, SourceMeasured, testNow, map[string]Reading{}), 200)
	assertEvent(t, onMeasured)

	// Reconnecting always emits an initial refresh so a disconnected client
	// can recover the latest dashboard even without another ingestion.
	_ = connect(device, SourceSimulation)
}

func TestIntegrationEvents(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "integration" {
		t.Skip("run make test-integration")
	}
	store, cache, device := realStore(t)
	eventHTTPContract(t, store, cache, device)
}

func TestE2EEvents(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "e2e" {
		t.Skip("run make test-e2e")
	}
	store, cache, device := realStore(t)
	eventHTTPContract(t, store, cache, device)
}
