package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"github.com/redis/go-redis/v9"
)

type sharedReading struct {
	Origin string `json:"origin"`
	Sample Sample `json:"sample"`
}

type observation struct {
	selection
	micros int64
}

type readingRelay struct {
	origin, channel string
	outbound        chan Sample

	mu     sync.Mutex
	recent [1024]observation
	next   int
	seen   map[observation]struct{}
}

func newReadingRelay(client *redis.Client) *readingRelay {
	return &readingRelay{
		origin: rand.Text(),
		// Redis Pub/Sub, unlike keys, is shared across logical databases.
		channel:  fmt.Sprintf("yukimiru:readings:v1:%d", client.Options().DB),
		outbound: make(chan Sample, 16),
		seen:     make(map[observation]struct{}),
	}
}

// A retry may land on a different replica. Keep only recent storage keys,
// never the measurement bodies, to suppress duplicate local deliveries.
func (relay *readingRelay) remember(sample Sample) bool {
	key := observation{selection{sample.DeviceID, sample.Source}, sample.ObservedAt.UnixMicro()}
	relay.mu.Lock()
	defer relay.mu.Unlock()
	if _, ok := relay.seen[key]; ok {
		return false
	}
	delete(relay.seen, relay.recent[relay.next])
	relay.recent[relay.next] = key
	relay.next = (relay.next + 1) % len(relay.recent)
	relay.seen[key] = struct{}{}
	return true
}

func (server Server) deliverReading(sample Sample) {
	if server.relay != nil && !server.relay.remember(sample) {
		return
	}
	server.eventsHub.notify(selection{device: sample.DeviceID, source: sample.Source})
	if server.Realtime != nil {
		now := server.Now()
		update := buildDashboard(sample.DeviceID, sample.Source, []Sample{sample}, now)
		update.Candidates = candidates(update, now)
		server.Realtime.Publish(update)
	}
}

// Only a successful POST can enqueue. Retrying a POST can repair a missed
// publication even if local delivery was already deduplicated.
func (relay *readingRelay) enqueue(sample Sample) {
	select {
	case relay.outbound <- sample:
	default:
		slog.Warn("reading relay queue full")
	}
}

func (relay *readingRelay) publish(ctx context.Context, client *redis.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case sample := <-relay.outbound:
			data, err := json.Marshal(sharedReading{Origin: relay.origin, Sample: sample})
			if err != nil || client.Publish(ctx, relay.channel, data).Err() != nil {
				slog.Warn("reading relay publish failed")
			}
		}
	}
}

func (server Server) receiveReadings(ctx context.Context, client *redis.Client) {
	sub := client.Subscribe(ctx, server.relay.channel)
	defer sub.Close()
	// Channel monitors the connection and automatically resubscribes.
	messages := sub.Channel(redis.WithChannelSize(16))
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-messages:
			if !ok {
				return
			}
			var reading sharedReading
			if json.Unmarshal([]byte(msg.Payload), &reading) != nil ||
				reading.Origin == "" || reading.Origin == server.relay.origin ||
				reading.Sample.validate(server.Now()) != nil {
				continue
			}
			server.deliverReading(reading.Sample)
		}
	}
}
