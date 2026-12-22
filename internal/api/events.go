package api

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	eventHeartbeat     = 15 * time.Second
	maxFallbackStreams = 512
	eventRefresh       = time.Minute
	eventWriteTimeout  = 5 * time.Second
	refreshMessage     = "data: refresh\n\n"
	heartbeatMessage   = ": heartbeat\n\n"
)

type selection struct{ device, source string }

type eventHub struct {
	mu          sync.Mutex
	subscribers map[selection]map[chan struct{}]struct{}
	slots       chan struct{}
}

func newEventHub() *eventHub {
	return &eventHub{subscribers: make(map[selection]map[chan struct{}]struct{}), slots: make(chan struct{}, maxFallbackStreams)}
}

func (hub *eventHub) subscribe(current selection) (<-chan struct{}, func()) {
	updates := make(chan struct{}, 1)
	hub.mu.Lock()
	if hub.subscribers[current] == nil {
		hub.subscribers[current] = make(map[chan struct{}]struct{})
	}
	hub.subscribers[current][updates] = struct{}{}
	hub.mu.Unlock()

	return updates, func() {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		delete(hub.subscribers[current], updates)
		if len(hub.subscribers[current]) == 0 {
			delete(hub.subscribers, current)
		}
	}
}

func (hub *eventHub) notify(current selection) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for subscriber := range hub.subscribers[current] {
		// One pending signal is sufficient because clients fetch the latest state.
		select {
		case subscriber <- struct{}{}:
		default:
		}
	}
}

func (server Server) events(w http.ResponseWriter, r *http.Request) {
	current := requestedSelection(r)
	if err := ValidateSelection(current.device, current.source); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.Method != http.MethodHead {
		select {
		case server.eventsHub.slots <- struct{}{}:
			defer func() { <-server.eventsHub.slots }()
		default:
			w.Header().Set("Retry-After", "15")
			fail(w, http.StatusServiceUnavailable, "fallback stream capacity reached")
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return
	}

	// Subscribe before sending the initial event. An ingestion completed during
	// the first write will then trigger a subsequent dashboard refresh.
	updates, unsubscribe := server.eventsHub.subscribe(current)
	defer unsubscribe()
	server.streamEvents(w, r, updates, eventHeartbeat, eventRefresh)
}

func (server Server) streamEvents(w http.ResponseWriter, r *http.Request, updates <-chan struct{}, heartbeatInterval, refreshInterval time.Duration) {
	controller := http.NewResponseController(w)
	send := func(message string) error {
		// Each write has a bounded deadline without applying the ordinary
		// server WriteTimeout to the complete lifetime of a streaming response.
		if err := controller.SetWriteDeadline(time.Now().Add(eventWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if _, err := io.WriteString(w, message); err != nil {
			return err
		}
		if err := controller.Flush(); err != nil {
			return err
		}
		if err := controller.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		return nil
	}
	if err := send(refreshMessage); err != nil {
		return
	}
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	refresh := time.NewTicker(refreshInterval)
	defer refresh.Stop()
	for {
		message := refreshMessage
		select {
		case <-r.Context().Done():
			return
		case <-server.StreamDone:
			return
		case <-updates:
		case <-heartbeat.C:
			message = heartbeatMessage
		case <-refresh.C:
		}
		if err := send(message); err != nil {
			return
		}
	}
}
