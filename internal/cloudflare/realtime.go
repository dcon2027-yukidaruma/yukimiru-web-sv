package cloudflare

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
	"github.com/pion/webrtc/v4"
)

const sfuBase = "https://rtc.live.cloudflare.com/v1/apps/"
const channelPrefix = "readings-"
const signalingTimeout = 45 * time.Second

type channelAllocation struct {
	ID        *uint16 `json:"id"`
	ErrorCode string  `json:"errorCode"`
}

type sfuResponse struct {
	SessionID   string                     `json:"sessionId"`
	Description *webrtc.SessionDescription `json:"sessionDescription"`
	Channel     *channelAllocation         `json:"dataChannel"`
	Channels    []channelAllocation        `json:"dataChannels"`
	ErrorCode   string                     `json:"errorCode"`
}

type signalingSession struct {
	id, source, publisher string
	expires               time.Time
	answered              bool
}

type publication struct {
	source  string
	message string
}

// Realtime owns the publisher connection and the restricted subscriber signaling API.
type Realtime struct {
	base, secret string
	client       *http.Client
	mu           sync.Mutex
	publisher    string
	pending      map[string]signalingSession
	updates      chan publication
}

func NewRealtime(appID, secret string) *Realtime {
	return &Realtime{base: sfuBase + url.PathEscape(appID), secret: secret, client: &http.Client{Timeout: 10 * time.Second}, pending: make(map[string]signalingSession), updates: make(chan publication, 128)}
}

func (rtc *Realtime) call(ctx context.Context, method, path string, body any) (sfuResponse, error) {
	var result sfuResponse
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return result, err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, rtc.base+path, reader)
	if err != nil {
		return result, err
	}
	request.Header.Set("Authorization", "Bearer "+rtc.secret)
	request.Header.Set("Content-Type", "application/json")
	response, err := rtc.client.Do(request)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return result, fmt.Errorf("SFU HTTP status %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		if errors.Is(err, io.EOF) && strings.HasSuffix(path, "/renegotiate") {
			return result, nil
		}
		return result, err
	}
	if result.ErrorCode != "" {
		return result, errors.New("SFU rejected signaling operation")
	}
	return result, nil
}

func sessionPath(id, operation string) string {
	return "/sessions/" + url.PathEscape(id) + operation
}

func (rtc *Realtime) establish(ctx context.Context) (string, *webrtc.SessionDescription, error) {
	created, err := rtc.call(ctx, http.MethodPost, "/sessions/new", nil)
	if err != nil {
		return "", nil, err
	}
	if created.SessionID == "" {
		return "", nil, errors.New("missing SFU session ID")
	}
	result, err := rtc.call(ctx, http.MethodPost, sessionPath(created.SessionID, "/datachannels/establish"), map[string]any{
		"dataChannel": map[string]string{"location": "remote", "dataChannelName": "server-events"},
	})
	if err != nil {
		return "", nil, err
	}
	if result.Description == nil || result.Description.Type != webrtc.SDPTypeOffer || result.Channel == nil || result.Channel.ID == nil || result.Channel.ErrorCode != "" {
		return "", nil, errors.New("SFU did not establish transport")
	}
	return created.SessionID, result.Description, nil
}

func (rtc *Realtime) answer(ctx context.Context, id string, description *webrtc.SessionDescription) error {
	_, err := rtc.call(ctx, http.MethodPut, sessionPath(id, "/renegotiate"), map[string]any{"sessionDescription": description})
	return err
}

func (rtc *Realtime) allocate(ctx context.Context, id, source, publisher string) (uint16, error) {
	channel := map[string]any{"location": "local", "dataChannelName": channelPrefix + source}
	if publisher != "" {
		channel["location"] = "remote"
		channel["sessionId"] = publisher
		channel["waitForAck"] = true
	}
	result, err := rtc.call(ctx, http.MethodPost, sessionPath(id, "/datachannels/new"), map[string]any{"dataChannels": []any{channel}})
	if err != nil {
		return 0, err
	}
	if len(result.Channels) != 1 || result.Channels[0].ID == nil || result.Channels[0].ErrorCode != "" {
		return 0, errors.New("SFU channel allocation failed")
	}
	return *result.Channels[0].ID, nil
}

func waitUntil(ctx context.Context, failed <-chan struct{}, ready func() bool) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-failed:
			return errors.New("WebRTC publisher closed")
		case <-ticker.C:
		}
	}
	return nil
}

func (rtc *Realtime) Publish(dashboard api.Dashboard) {
	// Realtime traffic is best effort. R2 has already durably stored the sample.
	// Keep the entire measurement and its server-derived states in one message.
	rtc.mu.Lock()
	ready := rtc.publisher != ""
	rtc.mu.Unlock()
	if !ready {
		return
	}
	dashboard.History = []api.Sample{}
	body, err := json.Marshal(dashboard)
	message := string(body)
	if err != nil || len(body) > 16<<10 {
		message = "refresh"
	}
	select {
	case rtc.updates <- publication{dashboard.Source, message}:
	default:
		// Subscribers periodically reconcile their history from R2.
	}
}

func (rtc *Realtime) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := rtc.runPublisher(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("Realtime publisher disconnected", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (rtc *Realtime) runPublisher(ctx context.Context) error {
	setup, cancel := context.WithTimeout(ctx, signalingTimeout)
	defer cancel()
	id, offer, err := rtc.establish(setup)
	if err != nil {
		return err
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}}})
	if err != nil {
		return err
	}
	defer pc.Close()
	failed := make(chan struct{})
	var once sync.Once
	fail := func() { once.Do(func() { close(failed) }) }
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed || state == webrtc.PeerConnectionStateDisconnected {
			fail()
		}
	})
	if err := pc.SetRemoteDescription(*offer); err != nil {
		return err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return err
	}
	select {
	case <-setup.Done():
		return setup.Err()
	case <-failed:
		return errors.New("publisher ICE failed")
	case <-gathered:
	}
	if err := rtc.answer(setup, id, pc.LocalDescription()); err != nil {
		return err
	}
	if err := waitUntil(setup, failed, func() bool { return pc.ConnectionState() == webrtc.PeerConnectionStateConnected }); err != nil {
		return err
	}
	channels := make(map[string]*webrtc.DataChannel)
	for _, source := range []string{api.SourceMeasured, api.SourceSimulation} {
		channelID, err := rtc.allocate(setup, id, source, "")
		if err != nil {
			return err
		}
		negotiated := true
		channel, err := pc.CreateDataChannel(channelPrefix+source, &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &channelID})
		if err != nil {
			return err
		}
		channel.OnClose(fail)
		channel.OnError(func(error) { fail() })
		if err := waitUntil(setup, failed, func() bool { return channel.ReadyState() == webrtc.DataChannelStateOpen }); err != nil {
			return err
		}
		channels[source] = channel
	}
	// Discard queued traffic from before the connection: subscribers load R2 on open.
	for pending := len(rtc.updates); pending > 0; pending-- {
		<-rtc.updates
	}
	rtc.mu.Lock()
	rtc.publisher = id
	rtc.mu.Unlock()
	defer func() { rtc.mu.Lock(); rtc.publisher = ""; rtc.mu.Unlock() }()
	slog.Info("Realtime publisher connected")
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-failed:
			return errors.New("publisher connection failed")
		case update := <-rtc.updates:
			channel := channels[update.source]
			if channel.BufferedAmount() > 1<<20 {
				continue
			}
			if err := channel.SendText(update.message); err != nil {
				return err
			}
		case <-heartbeat.C:
			for _, channel := range channels {
				if channel.BufferedAmount() > 1<<20 {
					return errors.New("publisher backpressure")
				}
				if err := channel.SendText("heartbeat"); err != nil {
					return err
				}
			}
		}
	}
}

func signalingJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (rtc *Realtime) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		signalingJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var input struct {
		Source      string                     `json:"source"`
		Token       string                     `json:"token"`
		Description *webrtc.SessionDescription `json:"sessionDescription"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF {
		signalingJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	unavailable := func() { signalingJSON(w, 503, map[string]string{"error": "Realtime unavailable"}) }
	rtc.mu.Lock()
	publisher := rtc.publisher
	now := time.Now()
	for token, pending := range rtc.pending {
		if now.After(pending.expires) || pending.publisher != publisher {
			delete(rtc.pending, token)
		}
	}
	if publisher == "" {
		rtc.mu.Unlock()
		unavailable()
		return
	}
	switch r.URL.Path {
	case "/api/v1/realtime/session":
		if input.Source != api.SourceMeasured && input.Source != api.SourceSimulation {
			rtc.mu.Unlock()
			signalingJSON(w, 400, map[string]string{"error": "invalid source"})
			return
		}
		if len(rtc.pending) >= 256 {
			rtc.mu.Unlock()
			unavailable()
			return
		}
		token := rand.Text()
		rtc.pending[token] = signalingSession{source: input.Source, publisher: publisher, expires: now.Add(signalingTimeout)}
		rtc.mu.Unlock()
		id, offer, err := rtc.establish(r.Context())
		rtc.mu.Lock()
		pending, ok := rtc.pending[token]
		if err != nil || !ok || publisher != rtc.publisher {
			delete(rtc.pending, token)
			rtc.mu.Unlock()
			unavailable()
			return
		}
		pending.id = id
		rtc.pending[token] = pending
		rtc.mu.Unlock()
		signalingJSON(w, 200, map[string]any{"token": token, "sessionDescription": offer})
	case "/api/v1/realtime/answer", "/api/v1/realtime/channel":
		pending, ok := rtc.pending[input.Token]
		answering := r.URL.Path == "/api/v1/realtime/answer"
		if !ok || pending.id == "" || pending.answered == answering || (answering && (input.Description == nil || input.Description.Type != webrtc.SDPTypeAnswer || input.Description.SDP == "")) {
			rtc.mu.Unlock()
			signalingJSON(w, 400, map[string]string{"error": "invalid signaling session"})
			return
		}
		// Consume the token while an operation is in flight to prevent duplicate mutations.
		delete(rtc.pending, input.Token)
		rtc.mu.Unlock()
		if answering {
			if err := rtc.answer(r.Context(), pending.id, input.Description); err != nil {
				unavailable()
				return
			}
			pending.answered = true
			rtc.mu.Lock()
			if rtc.publisher != pending.publisher {
				rtc.mu.Unlock()
				unavailable()
				return
			}
			rtc.pending[input.Token] = pending
			rtc.mu.Unlock()
			signalingJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		id, err := rtc.allocate(r.Context(), pending.id, pending.source, pending.publisher)
		if err != nil {
			unavailable()
			return
		}
		signalingJSON(w, 200, map[string]uint16{"channelId": id})
	default:
		rtc.mu.Unlock()
		signalingJSON(w, 404, map[string]string{"error": "not found"})
	}
}
