package cloudflare

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

// The two default channels keep their old names for clients without a device_id.
// Source is one of two fixed prefixes, and the device identifier is case sensitive.
func readingRoute(device, source string) string {
	if device == api.DefaultDevice {
		return source
	}
	return source + "-" + device
}

// This publisher does not track viewer disconnects. Bound its channels per
// connection and let excess subscriptions fall back to SSE.
const maxPublisherChannels = 64

type realtimeChannel interface {
	BufferedAmount() uint64
	SendText(string) error
}

type publisherChannels struct {
	mu         sync.RWMutex
	routes     map[string]realtimeChannel
	allocating chan struct{}
	open       func(context.Context, string) (realtimeChannel, error)
}

func newPublisherChannels(open func(context.Context, string) (realtimeChannel, error)) *publisherChannels {
	return &publisherChannels{routes: make(map[string]realtimeChannel), allocating: make(chan struct{}, 1), open: open}
}

func (c *publisherChannels) get(route string) realtimeChannel {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.routes[route]
}

func (c *publisherChannels) snapshot() []realtimeChannel {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Collect(maps.Values(c.routes))
}

func (c *publisherChannels) ensure(ctx context.Context, route string) error {
	if c.get(route) != nil {
		return nil
	}
	// Serialize SFU mutations without blocking publication, heartbeats or
	// subscribers of existing channels on a network call.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.allocating <- struct{}{}:
		defer func() { <-c.allocating }()
	}
	c.mu.RLock()
	existing, full := c.routes[route], len(c.routes) >= maxPublisherChannels
	c.mu.RUnlock()
	if existing != nil {
		return nil
	}
	if full {
		return errors.New("publisher channel limit reached")
	}
	channel, err := c.open(ctx, route)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.routes[route] = channel
	c.mu.Unlock()
	return nil
}
