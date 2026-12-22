package cloudflare

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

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
	latest     map[string]time.Time
	allocating chan struct{}
	open       func(context.Context, string) (realtimeChannel, error)
}

func newPublisherChannels(open func(context.Context, string) (realtimeChannel, error)) *publisherChannels {
	return &publisherChannels{routes: make(map[string]realtimeChannel), latest: make(map[string]time.Time), allocating: make(chan struct{}, 1), open: open}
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

// A compact subscription has its own channel, so old clients continue to
// receive complete dashboard frames during a rolling deployment.
func compactRoute(route string) string { return "v2-" + route }

func (c *publisherChannels) recordLatest(route string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.routes[route] != nil && at.After(c.latest[route]) {
		c.latest[route] = at
	}
}

type heartbeatTarget struct {
	route   string
	channel realtimeChannel
	latest  time.Time
}

func (c *publisherChannels) heartbeatTargets() []heartbeatTarget {
	c.mu.RLock()
	defer c.mu.RUnlock()
	targets := make([]heartbeatTarget, 0, len(c.routes))
	for route, channel := range c.routes {
		targets = append(targets, heartbeatTarget{route, channel, c.latest[route]})
	}
	return targets
}
