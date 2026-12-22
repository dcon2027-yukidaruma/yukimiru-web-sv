package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
	"github.com/pion/ice/v4"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/webrtc/v4"
)

// Both endpoints share Pion's in-memory loopback network. No sockets or STUN.
func loopbackPeers(t *testing.T) func() (*webrtc.PeerConnection, error) {
	t.Helper()
	network, err := vnet.NewNet(&vnet.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var engine webrtc.SettingEngine
	engine.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	engine.SetIncludeLoopbackCandidate(true)
	engine.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	engine.SetNet(network)
	return func() (*webrtc.PeerConnection, error) {
		return webrtc.NewAPI(webrtc.WithSettingEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	}
}

type receivedFrame struct {
	label string
	data  []byte
}

type localSession struct {
	id       string
	peer     *webrtc.PeerConnection
	channels map[string]*webrtc.DataChannel
	received chan receivedFrame
}

func newLocalSession(t *testing.T, rtc *Realtime, id string) *localSession {
	t.Helper()
	pc, err := rtc.newPeer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	s := &localSession{id, pc, make(map[string]*webrtc.DataChannel), make(chan receivedFrame, 8)}
	for i, name := range []string{"readings-measured", "readings-simulation", "readings-v2-measured", "readings-v2-simulation"} {
		negotiated, channelID := true, uint16(i+1)
		ch, err := pc.CreateDataChannel(name, &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &channelID})
		if err != nil {
			t.Fatal(err)
		}
		ch.OnMessage(func(msg webrtc.DataChannelMessage) {
			select {
			case s.received <- receivedFrame{name, msg.Data}:
			case <-t.Context().Done():
			}
		})
		s.channels[name] = ch
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
		t.Fatal("loopback ICE gathering timed out")
	}
	return s
}

func (s *localSession) signal(r *http.Request) (sfuResponse, error) {
	var reply sfuResponse
	switch r.Method + " " + r.URL.Path {
	case "POST /sessions/new":
		reply.SessionID = s.id
	case "POST /sessions/" + s.id + "/datachannels/establish":
		events := uint16(0)
		reply.Description = s.peer.LocalDescription()
		reply.Channel = &channelAllocation{ID: &events}
	case "PUT /sessions/" + s.id + "/renegotiate":
		var answer sfuResponse
		if err := json.NewDecoder(r.Body).Decode(&answer); err != nil || answer.Description == nil {
			return reply, errors.New("missing publisher SDP answer")
		}
		return reply, s.peer.SetRemoteDescription(*answer.Description)
	case "POST /sessions/" + s.id + "/datachannels/new":
		var req struct {
			DataChannels []struct{ Location, DataChannelName string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.DataChannels) != 1 {
			return reply, errors.New("invalid data channel request")
		}
		channel := s.channels[req.DataChannels[0].DataChannelName]
		if channel == nil || req.DataChannels[0].Location != "local" {
			return reply, fmt.Errorf("unexpected channel %+v", req.DataChannels[0])
		}
		reply.Channels = []channelAllocation{{ID: channel.ID()}}
	default:
		return reply, fmt.Errorf("unexpected signaling request %s %s", r.Method, r.URL.Path)
	}
	return reply, nil
}

func localSFU(sessions ...*localSession) fakeSFU {
	index := -1
	return func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/sessions/new" {
			index++
		}
		if index < 0 || index >= len(sessions) {
			return nil, fmt.Errorf("unexpected publisher session %d", index)
		}
		reply, err := sessions[index].signal(r)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(r.URL.Path, "/renegotiate") {
			return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
		}
		body, err := json.Marshal(reply)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
	}
}

func TestPublisherReconnectAndShutdown(t *testing.T) {
	synctest.Test(t, checkPublisherLifecycle)
}

func checkPublisherLifecycle(t *testing.T) {
	rtc := NewRealtime("app", "secret")
	rtc.base = "https://sfu.invalid"
	rtc.newPeer = loopbackPeers(t)
	sessions := []*localSession{newLocalSession(t, rtc, "first"), newLocalSession(t, rtc, "second")}
	rtc.client.Transport = localSFU(sessions...)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	done := make(chan struct{})
	// A frame queued before connection must never reach a new subscriber.
	rtc.updates <- publication{source: api.SourceMeasured, message: "stale"}
	go func() {
		defer close(done)
		rtc.Run(ctx)
	}()
	publisher := func() string {
		rtc.mu.Lock()
		defer rtc.mu.Unlock()
		return rtc.publisher
	}
	defer func() {
		cancel()
		select {
		case <-done:
			if publisher() != "" {
				t.Error("publisher still advertised after cancellation")
			}
		case <-time.After(3 * time.Second):
			t.Error("publisher did not stop on cancellation")
		}
	}()
	for i, s := range sessions {
		for publisher() != s.id {
			select {
			case <-ctx.Done():
				t.Fatalf("did not connect to %s", s.id)
			case <-time.After(10 * time.Millisecond):
			}
		}
		for _, source := range []string{api.SourceMeasured, api.SourceSimulation} {
			sample := reading(time.Now().UTC(), source)
			rtc.Publish(api.Dashboard{DeviceID: sample.DeviceID, Source: source, Latest: &sample, History: []api.Sample{sample}})
			seen := make(map[string]bool)
			for range 2 {
				select {
				case frame := <-s.received:
					var got api.Dashboard
					expectedLegacy := "readings-" + source
					expectedCompact := "readings-v2-" + source
					if json.Unmarshal(frame.data, &got) != nil || got.Latest == nil || got.Source != source || !got.Latest.ObservedAt.Equal(sample.ObservedAt) || len(got.History) != 0 || seen[frame.label] || (frame.label != expectedLegacy && frame.label != expectedCompact) {
						t.Fatalf("unexpected %s frame on %s: %s", s.id, frame.label, frame.data)
					}
					if frame.label == expectedCompact {
						var compact compactSnapshot
						if json.Unmarshal(frame.data, &compact) != nil || compact.Type != "snapshot" || compact.CandidateRevision == "" {
							t.Fatalf("invalid compact frame: %s", frame.data)
						}
					}
					seen[frame.label] = true
				case <-ctx.Done():
					t.Fatalf("missing %s frame on %s", source, s.id)
				}
			}
		}
		if i == 0 {
			// synctest advances the heartbeat and reconnect timers without real sleeps.
			seen := make(map[string]bool)
			for range s.channels {
				select {
				case frame := <-s.received:
					valid := string(frame.data) == "heartbeat"
					if strings.HasPrefix(frame.label, "readings-v2-") {
						var heartbeat struct {
							Type       string
							ObservedAt *time.Time `json:"observed_at"`
						}
						valid = json.Unmarshal(frame.data, &heartbeat) == nil && heartbeat.Type == "heartbeat" && heartbeat.ObservedAt != nil
					}
					if !valid || seen[frame.label] {
						t.Fatalf("unexpected heartbeat on %s: %s", frame.label, frame.data)
					}
					seen[frame.label] = true
				case <-ctx.Done():
					t.Fatal("missing publisher heartbeat")
				}
			}
			if err := s.channels["readings-measured"].Close(); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if publisher() != "" {
				t.Error("closed publisher still advertised during reconnect")
			}
			rtc.updates <- publication{source: api.SourceMeasured, message: "stale"}
		}
	}
}

func TestPublisherReleasesPeerOnSignalingFailure(t *testing.T) {
	for _, path := range []string{"/renegotiate", "/datachannels/new"} {
		t.Run(path, func(t *testing.T) {
			rtc := NewRealtime("app", "secret")
			rtc.base = "https://sfu.invalid"
			rtc.newPeer = loopbackPeers(t)
			sfu := localSFU(newLocalSession(t, rtc, "failed"))
			pc, err := rtc.newPeer()
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			rtc.newPeer = func() (*webrtc.PeerConnection, error) { return pc, nil }
			rtc.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, path) {
					return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
				}
				return sfu(r)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := rtc.runPublisher(ctx); err == nil || !strings.Contains(err.Error(), "403") {
				t.Fatalf("expected SFU rejection, got %v", err)
			}
			if pc.ConnectionState() != webrtc.PeerConnectionStateClosed || rtc.publisher != "" {
				t.Fatal("publisher peer was not released after failed setup")
			}
		})
	}
}

func TestPublisherSetupFailure(t *testing.T) {
	for name, response := range map[string]string{
		"bad JSON":          "{",
		"signaling error":   `{"errorCode":"unavailable"}`,
		"missing session":   `{}`,
		"missing transport": `{"sessionId":"session"}`,
	} {
		t.Run(name, func(t *testing.T) {
			rtc := NewRealtime("app", "secret")
			rtc.newPeer = loopbackPeers(t)
			rtc.client.Transport = fakeSFU(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
			})
			if err := rtc.runPublisher(t.Context()); err == nil || rtc.publisher != "" {
				t.Fatalf("setup should fail without exposing a publisher: %v", err)
			}
		})
	}
}

func TestRealtimeInvalidSignalingRequests(t *testing.T) {
	rtc := NewRealtime("app", "secret")
	rtc.client.Transport = fakeSFU(func(*http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	})
	for _, tc := range []struct {
		publisher, method, operation, body string
		status                             int
	}{
		{"", "POST", "session", `{"source":"measured"}`, 503},
		{"active", "GET", "session", "", 405},
		{"active", "POST", "unknown", "{}", 404},
		{"active", "POST", "session", "{}{}", 400},
		{"active", "POST", "session", `{"source":"unknown"}`, 400},
		{"active", "POST", "session", `{"source":"simulation"}`, 503},
	} {
		rtc.publisher = tc.publisher
		w := httptest.NewRecorder()
		rtc.ServeHTTP(w, httptest.NewRequest(tc.method, "/api/v1/realtime/"+tc.operation, strings.NewReader(tc.body)))
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s %s: got %d (%s), want %d without caching", tc.method, tc.operation, tc.body, w.Code, w.Body, tc.status)
		}
	}
}

func TestWaitUntilInterrupted(t *testing.T) {
	notReady := func() bool { return false }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waitUntil(ctx, nil, notReady); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	failed := make(chan struct{})
	close(failed)
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := waitUntil(ctx, failed, notReady); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Error("closed peer should interrupt setup")
	}
}
