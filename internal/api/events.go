package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	eventHeartbeat     = 15 * time.Second
	snapshotHeartbeat  = 30 * time.Second
	eventRefresh       = time.Minute
	eventWriteTimeout  = 5 * time.Second
	maxLiveConnections = 16384
	refreshMessage     = "data: refresh\n\n"
	heartbeatMessage   = ": heartbeat\n\n"
)

type selection struct{ device, source string }

type eventHub struct {
	mu          sync.Mutex
	subscribers map[selection]map[chan struct{}]struct{}
	snapshots   map[selection]map[chan string]struct{}
	slots       chan struct{}
}

func newEventHub() *eventHub {
	return &eventHub{
		subscribers: make(map[selection]map[chan struct{}]struct{}),
		snapshots:   make(map[selection]map[chan string]struct{}),
		slots:       make(chan struct{}, maxLiveConnections),
	}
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

// Each listener holds just one pending frame. The encoded snapshot is shared
// across all subscribers for that selection and newer readings replace queued ones.
func (hub *eventHub) subscribeSnapshots(current selection) (<-chan string, func()) {
	updates := make(chan string, 1)
	hub.mu.Lock()
	if hub.snapshots[current] == nil {
		hub.snapshots[current] = make(map[chan string]struct{})
	}
	hub.snapshots[current][updates] = struct{}{}
	hub.mu.Unlock()
	return updates, func() {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		delete(hub.snapshots[current], updates)
		if len(hub.snapshots[current]) == 0 {
			delete(hub.snapshots, current)
		}
	}
}

func (hub *eventHub) publish(current selection, snapshot Dashboard) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	listeners := hub.snapshots[current]
	if len(listeners) == 0 {
		return
	}
	snapshot.History = []Sample{}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	frame := "data: " + string(body) + "\n\n"
	for listener := range listeners {
		select {
		case <-listener:
		default:
		}
		listener <- frame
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
			w.Header().Set("Retry-After", "5")
			fail(w, http.StatusServiceUnavailable, "live connections are busy")
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return
	}

	if r.URL.Query().Get("format") == "snapshot" {
		updates, unsubscribe := server.eventsHub.subscribeSnapshots(current)
		defer unsubscribe()
		server.streamSnapshots(w, r, updates)
		return
	}
	// Subscribe before sending the initial event. An ingestion completed during
	// the first write will then trigger a subsequent dashboard refresh.
	updates, unsubscribe := server.eventsHub.subscribe(current)
	defer unsubscribe()
	server.streamEvents(w, r, updates, eventHeartbeat, eventRefresh)
}

func streamSender(w http.ResponseWriter) func(string) error {
	controller := http.NewResponseController(w)
	return func(message string) error {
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
}

func (server Server) streamSnapshots(w http.ResponseWriter, r *http.Request, updates <-chan string) {
	send := streamSender(w)
	if err := send(": connected\n\n"); err != nil {
		return
	}
	heartbeat := time.NewTicker(snapshotHeartbeat)
	defer heartbeat.Stop()
	for {
		var message string
		select {
		case <-r.Context().Done():
			return
		case <-server.StreamDone:
			return
		case message = <-updates:
		case <-heartbeat.C:
			message = heartbeatMessage
		}
		if err := send(message); err != nil {
			return
		}
	}
}

func (server Server) streamEvents(w http.ResponseWriter, r *http.Request, updates <-chan struct{}, heartbeatInterval, refreshInterval time.Duration) {
	send := streamSender(w)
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
