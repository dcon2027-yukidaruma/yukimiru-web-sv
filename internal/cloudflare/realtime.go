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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
	"github.com/pion/webrtc/v4"
	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

const sfuBase = "https://rtc.live.cloudflare.com/v1/apps/"
const channelPrefix = "readings-"
const signalingTimeout = 45 * time.Second
const maxConcurrentEstablish = 128
const maxConcurrentCompletion = 256
const admissionsPerSecond = 150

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

type publication struct {
	source  string // Same route key as the viewer's signaling session.
	message string
}

// Realtime owns the publisher connection and the restricted subscriber signaling API.
type Realtime struct {
	base, secret    string
	client          *http.Client
	newPeer         func() (*webrtc.PeerConnection, error)
	mu              sync.Mutex
	publisher       string
	channels        *publisherChannels
	pending         map[string]signalingSession
	nextCleanup     time.Time
	establishSlots  chan struct{}
	completionSlots chan struct{}
	admission       *rate.Limiter
	retrySchedule   admissionSchedule
	shared          *redis.Client
	updates         chan publication
	deliveries      deliveryCounters
	signaling       signalingCounters
}

func NewRealtime(appID, secret string) *Realtime {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = maxConcurrentEstablish + maxConcurrentCompletion + 8
	transport.MaxIdleConnsPerHost = transport.MaxIdleConns
	transport.MaxConnsPerHost = transport.MaxIdleConns
	return &Realtime{
		base:   sfuBase + url.PathEscape(appID),
		secret: secret,
		client: &http.Client{Timeout: 10 * time.Second, Transport: transport},
		newPeer: func() (*webrtc.PeerConnection, error) {
			return webrtc.NewPeerConnection(webrtc.Configuration{
				ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:stun.cloudflare.com:3478"}}},
			})
		},
		pending:         make(map[string]signalingSession),
		establishSlots:  make(chan struct{}, maxConcurrentEstablish),
		completionSlots: make(chan struct{}, maxConcurrentCompletion),
		admission:       rate.NewLimiter(admissionsPerSecond, maxConcurrentEstablish),
		updates:         make(chan publication, 128),
	}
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

func (rtc *Realtime) allocate(ctx context.Context, id, route, publisher string) (uint16, error) {
	channel := map[string]any{"location": "local", "dataChannelName": channelPrefix + route}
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

type compactSnapshot struct {
	Type              string            `json:"type"`
	DeviceID          string            `json:"device_id"`
	Source            string            `json:"source"`
	Latest            *api.Sample       `json:"latest"`
	ServerTime        time.Time         `json:"server_time"`
	Stale             bool              `json:"stale"`
	SensorStates      map[string]string `json:"sensor_states"`
	CandidateRevision string            `json:"candidate_revision"`
}

func compactReading(dashboard api.Dashboard) compactSnapshot {
	return compactSnapshot{"snapshot", dashboard.DeviceID, dashboard.Source, dashboard.Latest, dashboard.ServerTime, dashboard.Stale, dashboard.SensorStates, api.CandidateRevision(dashboard.Candidates)}
}

func (rtc *Realtime) Publish(dashboard api.Dashboard) {
	// Realtime traffic is best effort. MariaDB already has the observation.
	rtc.mu.Lock()
	ready := rtc.publisher != ""
	channels := rtc.channels
	rtc.mu.Unlock()
	if !ready {
		rtc.deliveries.notConnected.Add(1)
		return
	}
	route := readingRoute(dashboard.DeviceID, dashboard.Source)
	compact := compactRoute(route)
	legacyReady := channels == nil || channels.get(route) != nil
	compactReady := channels != nil && channels.get(compact) != nil
	if !legacyReady && !compactReady {
		rtc.deliveries.noChannel.Add(1)
		return
	}
	if legacyReady {
		dashboard.History = []api.Sample{}
		rtc.queuePublication(route, dashboard)
	}
	if compactReady {
		if dashboard.Latest != nil {
			channels.recordLatest(compact, dashboard.Latest.ObservedAt)
		}
		rtc.queuePublication(compact, compactReading(dashboard))
	}
}

func (rtc *Realtime) queuePublication(route string, frame any) {
	body, err := json.Marshal(frame)
	message := string(body)
	if err != nil || len(body) > 16<<10 {
		message = "refresh"
	}
	select {
	case rtc.updates <- publication{route, message}:
	default:
		rtc.deliveries.queueFull.Add(1)
	}
}

func (rtc *Realtime) discardQueued() {
	// Subscribers load R2 on open, so queued updates from the previous connection are stale.
	n := len(rtc.updates)
	for range n {
		<-rtc.updates
	}
	rtc.deliveries.staleQueue.Add(int64(n))
}

func (rtc *Realtime) sendPublication(channel realtimeChannel, message string) error {
	if channel == nil {
		rtc.deliveries.noChannel.Add(1)
		return nil
	}
	if channel.BufferedAmount() > 1<<20 {
		rtc.deliveries.backpressure.Add(1)
		return nil
	}
	if err := channel.SendText(message); err != nil {
		rtc.deliveries.failed.Add(1)
		return err
	}
	rtc.deliveries.sent.Add(1)
	return nil
}

// Ready reports whether the SFU publisher has an established transport.
func (rtc *Realtime) Ready() bool {
	rtc.mu.Lock()
	defer rtc.mu.Unlock()
	return rtc.publisher != "" && rtc.channels != nil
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
	pc, err := rtc.newPeer()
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
	channels := newPublisherChannels(func(ctx context.Context, route string) (realtimeChannel, error) {
		channelID, err := rtc.allocate(ctx, id, route, "")
		if err != nil {
			return nil, err
		}
		negotiated := true
		channel, err := pc.CreateDataChannel(channelPrefix+route, &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &channelID})
		if err != nil {
			return nil, err
		}
		if err := waitUntil(ctx, failed, func() bool { return channel.ReadyState() == webrtc.DataChannelStateOpen }); err != nil {
			_ = channel.Close()
			return nil, err
		}
		channel.OnClose(fail)
		channel.OnError(func(error) { fail() })
		return channel, nil
	})
	for _, source := range []string{api.SourceMeasured, api.SourceSimulation, compactRoute(api.SourceMeasured), compactRoute(api.SourceSimulation)} {
		if err := channels.ensure(setup, source); err != nil {
			return err
		}
	}
	rtc.discardQueued()
	rtc.mu.Lock()
	rtc.publisher, rtc.channels = id, channels
	rtc.mu.Unlock()
	defer func() {
		rtc.mu.Lock()
		rtc.publisher, rtc.channels = "", nil
		rtc.mu.Unlock()
	}()
	slog.Info("Realtime publisher connected")
	return rtc.publishLoop(ctx, failed, channels)
}

func (rtc *Realtime) publishLoop(ctx context.Context, failed <-chan struct{}, channels *publisherChannels) error {
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	compactTick := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-failed:
			return errors.New("publisher connection failed")
		case update := <-rtc.updates:
			if err := rtc.sendPublication(channels.get(update.source), update.message); err != nil {
				return err
			}
		case <-heartbeat.C:
			compactTick = !compactTick
			for _, target := range channels.heartbeatTargets() {
				// Legacy clients still receive a heartbeat every 10 seconds.
				if strings.HasPrefix(target.route, "v2-") && !compactTick {
					continue
				}
				if target.channel.BufferedAmount() > 1<<20 {
					return errors.New("publisher backpressure")
				}
				message := "heartbeat"
				if strings.HasPrefix(target.route, "v2-") {
					// A lost update is detectable even when all viewers are idle.
					frame := struct {
						Type       string     `json:"type"`
						ServerTime time.Time  `json:"server_time"`
						ObservedAt *time.Time `json:"observed_at,omitempty"`
					}{Type: "heartbeat", ServerTime: time.Now().UTC()}
					if !target.latest.IsZero() {
						frame.ObservedAt = &target.latest
					}
					body, err := json.Marshal(frame)
					if err != nil {
						return err
					}
					message = string(body)
				}
				if err := target.channel.SendText(message); err != nil {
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
		DeviceID    *string                    `json:"device_id"`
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
	unavailable := func() {
		rtc.signaling.unavailable.Add(1)
		signalingJSON(w, 503, map[string]string{"error": "Realtime unavailable"})
	}
	busy := func() {
		rtc.signaling.busy.Add(1)
		delay := 2
		if r.URL.Path == "/api/v1/realtime/session" {
			delay = rtc.retrySchedule.retryAfter(time.Now())
		}
		w.Header().Set("Retry-After", strconv.Itoa(delay))
		signalingJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Realtime connection capacity reached"})
	}
	rtc.mu.Lock()
	publisher, channels := rtc.publisher, rtc.channels
	rtc.mu.Unlock()
	if publisher == "" {
		unavailable()
		return
	}
	ctx := r.Context()
	pending := signalingSession{token: input.Token, publisher: publisher}
	switch r.URL.Path {
	case "/api/v1/realtime/session":
		device := api.DefaultDevice
		if input.DeviceID != nil {
			device = *input.DeviceID
		}
		if err := api.ValidateSelection(device, input.Source); err != nil {
			signalingJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		// Keep new SFU session creation bounded while already admitted
		// subscribers can finish their answer and channel operations.
		select {
		case rtc.establishSlots <- struct{}{}:
			defer func() { <-rtc.establishSlots }()
		default:
			busy()
			return
		}
		if !rtc.admission.Allow() {
			busy()
			return
		}
		pending.token, pending.source = rand.Text(), readingRoute(device, input.Source)
		if r.URL.Query().Get("protocol") == "2" {
			pending.source = compactRoute(pending.source)
		}
		if _, err := rtc.advance(ctx, pending, "", establishing); err != nil {
			if errors.Is(err, errSignalingCapacity) {
				busy()
			} else {
				unavailable()
			}
			return
		}
		id, offer, err := rtc.establish(ctx)
		if err != nil {
			rtc.releaseSignaling(ctx, pending, establishing)
			unavailable()
			return
		}
		pending.id = id
		if _, err := rtc.advance(ctx, pending, establishing, offered); err != nil {
			rtc.releaseSignaling(ctx, pending, establishing, offered)
			unavailable()
			return
		}
		rtc.signaling.offered.Add(1)
		signalingJSON(w, 200, map[string]any{"token": pending.token, "sessionDescription": offer})
	case "/api/v1/realtime/cancel":
		// The opaque token authorizes cancellation of an unfinished handshake.
		// A completed channel has already removed its reservation.
		for _, phase := range []string{offered, answering, answered} {
			_, err := rtc.advance(ctx, pending, phase, "")
			if err == nil {
				break
			}
			if !errors.Is(err, errInvalidSession) {
				unavailable()
				return
			}
		}
		signalingJSON(w, 200, map[string]bool{"ok": true})
	case "/api/v1/realtime/answer", "/api/v1/realtime/channel":
		// Existing offers have separate capacity to finish before their TTL.
		select {
		case rtc.completionSlots <- struct{}{}:
			defer func() { <-rtc.completionSlots }()
		default:
			busy()
			return
		}
		invalid := func() { signalingJSON(w, 400, map[string]string{"error": "invalid signaling session"}) }
		from, to := answered, ""
		if r.URL.Path == "/api/v1/realtime/answer" {
			if input.Description == nil || input.Description.Type != webrtc.SDPTypeAnswer || input.Description.SDP == "" {
				invalid()
				return
			}
			from, to = offered, answering
		}
		pending, err := rtc.advance(ctx, pending, from, to)
		if errors.Is(err, errInvalidSession) {
			invalid()
			return
		}
		if err != nil {
			unavailable()
			return
		}
		if to == answering {
			if err := rtc.answer(ctx, pending.id, input.Description); err != nil {
				rtc.releaseSignaling(ctx, pending, answering)
				unavailable()
				return
			}
			if _, err := rtc.advance(ctx, pending, answering, answered); err != nil {
				rtc.releaseSignaling(ctx, pending, answering, answered)
				unavailable()
				return
			}
			signalingJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), signalingTimeout)
		defer cancel()
		if channels != nil && channels.ensure(ctx, pending.source) != nil {
			unavailable()
			return
		}
		id, err := rtc.allocate(ctx, pending.id, pending.source, pending.publisher)
		rtc.mu.Lock()
		current := rtc.publisher == pending.publisher
		rtc.mu.Unlock()
		if err != nil || !current {
			unavailable()
			return
		}
		rtc.signaling.completed.Add(1)
		signalingJSON(w, 200, map[string]any{"channelId": id, "channelName": channelPrefix + pending.source})
	default:
		signalingJSON(w, 404, map[string]string{"error": "not found"})
	}
}
