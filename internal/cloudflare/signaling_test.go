package cloudflare

import (
	"encoding/json"
	"fmt"
	"golang.org/x/time/rate"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func signalingNode(t *testing.T, store *miniredis.Miniredis, publisher string) *Realtime {
	t.Helper()
	rtc := NewRealtime("app", "secret")
	rtc.publisher = publisher
	if store != nil {
		client := redis.NewClient(&redis.Options{Addr: store.Addr(), MaxRetries: -1})
		t.Cleanup(func() { _ = client.Close() })
		rtc.ShareSignaling(client)
	}
	rtc.client = &http.Client{Transport: fakeSFU(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.HasSuffix(r.URL.Path, "/sessions/new"):
			body = `{"sessionId":"viewer"}`
		case strings.HasSuffix(r.URL.Path, "/sessions/viewer/datachannels/establish"):
			body = `{"sessionDescription":{"type":"offer","sdp":"sdp"},"dataChannel":{"id":0}}`
		case strings.HasSuffix(r.URL.Path, "/sessions/viewer/renegotiate"):
			body = `{}`
		case strings.HasSuffix(r.URL.Path, "/sessions/viewer/datachannels/new"):
			request, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(request), `"sessionId":"`+publisher+`"`) || !strings.Contains(string(request), `"dataChannelName":"readings-measured"`) {
				t.Errorf("unexpected channel allocation: %s", request)
			}
			body = `{"dataChannels":[{"id":5}]}`
		default:
			t.Errorf("unexpected SFU operation: %s", r.URL.Path)
			return nil, fmt.Errorf("unexpected SFU operation")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return rtc
}

func signalRequest(rtc *Realtime, operation, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	rtc.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/realtime/"+operation, strings.NewReader(body)))
	return w
}

func expectSignal(t *testing.T, rtc *Realtime, operation, body string, status int) {
	t.Helper()
	w := signalRequest(rtc, operation, body)
	if w.Code != status {
		t.Fatalf("%s returned %d, want %d: %s", operation, w.Code, status, w.Body.String())
	}
}

func startSignaling(t *testing.T, rtc *Realtime) (answer, channel string) {
	t.Helper()
	w := signalRequest(rtc, "session", `{"source":"measured"}`)
	var s struct{ Token string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &s) != nil || s.Token == "" {
		t.Fatalf("session returned %d: %s", w.Code, w.Body.String())
	}
	return `{"token":"` + s.Token + `","sessionDescription":{"type":"answer","sdp":"sdp"}}`, `{"token":"` + s.Token + `"}`
}

func TestSharedSignalingHandoff(t *testing.T) {
	store := miniredis.RunT(t)
	a := signalingNode(t, store, "first")
	b := signalingNode(t, store, "second")
	answer, channel := startSignaling(t, a)
	expectSignal(t, b, "channel", channel, 400)
	expectSignal(t, b, "answer", channel, 400)
	expectSignal(t, b, "answer", answer, 200)
	expectSignal(t, a, "answer", answer, 400)
	expectSignal(t, a, "channel", channel, 200)
	expectSignal(t, b, "channel", channel, 400)

	// The SFU owns the viewer transport. Even an unfinished handshake can
	// continue after the original publisher goes away.
	answer, channel = startSignaling(t, a)
	a.publisher = ""
	_ = a.shared.Close()
	expectSignal(t, a, "answer", answer, 503)
	expectSignal(t, b, "answer", answer, 200)
	expectSignal(t, b, "channel", channel, 200)
	answer, channel = startSignaling(t, b)
	expectSignal(t, b, "answer", answer, 200)
	expectSignal(t, b, "channel", channel, 200)
	if len(store.Keys()) != 0 {
		t.Fatal("completed sessions were retained")
	}
}

func TestSharedSignalingCannotReplayDuringAnswer(t *testing.T) {
	store := miniredis.RunT(t)
	a := signalingNode(t, store, "first")
	b := signalingNode(t, store, "second")
	answer, channel := startSignaling(t, a)
	transport := b.client.Transport
	b.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
		expectSignal(t, a, "answer", answer, 400)
		expectSignal(t, a, "channel", channel, 400)
		return transport.RoundTrip(r)
	})
	expectSignal(t, b, "answer", answer, 200)
	expectSignal(t, a, "channel", channel, 200)
}

func TestSharedSignalingDeadlineAndIsolation(t *testing.T) {
	store := miniredis.RunT(t)
	a := signalingNode(t, store, "first")
	b := signalingNode(t, store, "second")
	other := signalingNode(t, store, "third")
	other.base = sfuBase + "other"
	answer, channel := startSignaling(t, a)
	expectSignal(t, other, "answer", answer, 400)
	store.FastForward(signalingTimeout - time.Second)
	expectSignal(t, b, "answer", answer, 200)
	store.FastForward(time.Second)
	expectSignal(t, a, "channel", channel, 400)
	answer, _ = startSignaling(t, a)
	store.FastForward(signalingTimeout)
	expectSignal(t, b, "answer", answer, 400)
}

func TestSignalingCapacity(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			var store *miniredis.Miniredis
			if shared {
				store = miniredis.RunT(t)
			}
			a := signalingNode(t, store, "first")
			a.admission = rate.NewLimiter(rate.Inf, 0)
			b := a
			if shared {
				b = signalingNode(t, store, "second")
			}
			for range maxPending {
				startSignaling(t, a)
			}
			busy := signalRequest(b, "session", `{"source":"measured"}`)
			if busy.Code != 429 || busy.Header().Get("Retry-After") != "2" {
				t.Fatalf("unexpected capacity response: %d %s", busy.Code, busy.Body.String())
			}
			if shared {
				store.FastForward(signalingTimeout)
			} else {
				a.publisher = "reconnected"
			}
			startSignaling(t, b)
		})
	}
}

func TestSharedSignalingFailure(t *testing.T) {
	store := miniredis.RunT(t)
	rtc := signalingNode(t, store, "first")
	answer, channel := startSignaling(t, rtc)
	rtc.client.Transport = fakeSFU(func(*http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	})
	expectSignal(t, rtc, "answer", answer, 503)
	expectSignal(t, rtc, "answer", answer, 400)
	expectSignal(t, rtc, "channel", channel, 400)
	expectSignal(t, rtc, "session", `{"source":"measured"}`, 503)
	if len(store.Keys()) > 0 {
		t.Fatal("failed SFU calls did not release their reservation")
	}
	_ = rtc.shared.Close()
	expectSignal(t, rtc, "session", `{"source":"measured"}`, 503)
	expectSignal(t, rtc, "answer", answer, 503)
	if len(rtc.pending) != 0 {
		t.Fatal("unavailable Redis caused a partial local handshake")
	}
}

func TestSignalingPublisherChangedInFlight(t *testing.T) {
	rtc := signalingNode(t, nil, "first")
	transport := rtc.client.Transport
	rtc.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
		rtc.mu.Lock()
		rtc.publisher = "replacement"
		rtc.mu.Unlock()
		return transport.RoundTrip(r)
	})
	expectSignal(t, rtc, "session", `{"source":"measured"}`, 503)
}

func TestSharedSignalingExpiresDuringAnswer(t *testing.T) {
	store := miniredis.RunT(t)
	rtc := signalingNode(t, store, "first")
	answer, channel := startSignaling(t, rtc)
	transport := rtc.client.Transport
	rtc.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
		store.FastForward(signalingTimeout)
		return transport.RoundTrip(r)
	})
	expectSignal(t, rtc, "answer", answer, 503)
	expectSignal(t, rtc, "channel", channel, 400)
}

func TestSignalingPendingBurst(t *testing.T) {
	const viewers = 1000
	rtc := signalingNode(t, nil, "burst")
	rtc.admission = rate.NewLimiter(rate.Inf, 0)
	accepted := 0
	tokens := make([]string, 0, viewers)
	for range viewers {
		w := signalRequest(rtc, "session", `{"source":"measured"}`)
		if w.Code != http.StatusOK {
			continue
		}
		var body struct{ Token string }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		accepted++
		tokens = append(tokens, body.Token)
	}
	t.Logf("emulated SFU: %d of %d overlapping offers admitted", accepted, viewers)
	if accepted != viewers {
		t.Fatalf("admitted %d of %d viewers", accepted, viewers)
	}
	for _, token := range tokens {
		body := fmt.Sprintf(`{"token":%q}`, token)
		expectSignal(t, rtc, "cancel", body, 200)
	}
	if len(rtc.pending) != 0 {
		t.Fatal("canceled offers retained reservations")
	}
}

func TestSignalingEstablishAdmission(t *testing.T) {
	rtc := signalingNode(t, nil, "burst")
	rtc.admission = rate.NewLimiter(rate.Inf, 0)
	started := make(chan struct{}, maxConcurrentEstablish)
	release := make(chan struct{})
	original := rtc.client.Transport
	rtc.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/sessions/new") {
			started <- struct{}{}
			<-release
		}
		return original.RoundTrip(r)
	})
	var workers sync.WaitGroup
	for range maxConcurrentEstablish {
		workers.Go(func() {
			if w := signalRequest(rtc, "session", `{"source":"measured"}`); w.Code != 200 {
				t.Errorf("admitted session failed: %d", w.Code)
			}
		})
	}
	for range maxConcurrentEstablish {
		<-started
	}
	busy := signalRequest(rtc, "session", `{"source":"measured"}`)
	if busy.Code != 429 || busy.Header().Get("Retry-After") == "" {
		t.Errorf("overloaded establishment returned %d", busy.Code)
	}
	close(release)
	workers.Wait()
	startSignaling(t, rtc)
}

func TestSignalingCancellationWhileAnswering(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			var store *miniredis.Miniredis
			if shared {
				store = miniredis.RunT(t)
			}
			rtc := signalingNode(t, store, "cancel")
			answer, channel := startSignaling(t, rtc)
			started := make(chan struct{})
			release := make(chan struct{})
			original := rtc.client.Transport
			rtc.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/renegotiate") {
					close(started)
					<-release
				}
				return original.RoundTrip(r)
			})
			finished := make(chan int, 1)
			go func() { finished <- signalRequest(rtc, "answer", answer).Code }()
			<-started
			expectSignal(t, rtc, "cancel", channel, 200)
			close(release)
			if code := <-finished; code != 503 {
				t.Fatalf("canceled answer returned %d", code)
			}
			expectSignal(t, rtc, "channel", channel, 400)
			expectSignal(t, rtc, "cancel", channel, 200)
			if len(rtc.pending) != 0 || (store != nil && len(store.Keys()) != 0) {
				t.Fatal("canceled session retained a reservation")
			}
		})
	}
}

func TestNewSessionRateDoesNotBlockCompletion(t *testing.T) {
	rtc := signalingNode(t, nil, "limited")
	rtc.admission = rate.NewLimiter(0, 1)
	answer, channel := startSignaling(t, rtc)
	expectSignal(t, rtc, "session", `{"source":"measured"}`, 429)
	expectSignal(t, rtc, "answer", answer, 200)
	expectSignal(t, rtc, "channel", channel, 200)
}

func TestCompletionCapacityPreservesReservation(t *testing.T) {
	rtc := signalingNode(t, nil, "completion")
	answer, channel := startSignaling(t, rtc)
	for range maxConcurrentCompletion {
		rtc.completionSlots <- struct{}{}
	}
	expectSignal(t, rtc, "answer", answer, 429)
	for range maxConcurrentCompletion {
		<-rtc.completionSlots
	}
	expectSignal(t, rtc, "answer", answer, 200)
	expectSignal(t, rtc, "channel", channel, 200)
}

func TestAdmissionRetryScheduleIsBoundedAndDistributesClients(t *testing.T) {
	var schedule admissionSchedule
	now := time.Now()
	if got := schedule.retryAfter(now); got != 2 {
		t.Fatalf("first retry: %d", got)
	}
	for range 1500 {
		schedule.retryAfter(now)
	}
	if got := schedule.retryAfter(now); got < 11 || got > 13 {
		t.Fatalf("distributed retry: %d", got)
	}
	for range 15000 {
		schedule.retryAfter(now)
	}
	if got := schedule.retryAfter(now); got != 60 {
		t.Fatalf("bounded retry: %d", got)
	}
	if got := schedule.retryAfter(now.Add(61 * time.Second)); got != 2 {
		t.Fatalf("reset retry: %d", got)
	}
}
