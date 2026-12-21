package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

func monitoredDevices(value string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	devices := strings.Split(value, ",")
	seen := make(map[string]bool)
	for i, id := range devices {
		id = strings.TrimSpace(id)
		// Tag values are case-insensitive. Avoid merging two devices in Datadog.
		key := strings.ToLower(id)
		if !api.ValidDeviceID(id) || seen[key] {
			return nil, errors.New("MONITORED_DEVICES must contain distinct valid device IDs")
		}
		seen[key] = true
		devices[i] = id
	}
	return devices, nil
}

func measuredState(ctx context.Context, store api.LatestStore, device string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	samples, err := store.Latest(ctx, device, api.SourceMeasured)
	switch {
	case err != nil:
		return "read_error"
	case len(samples) == 0:
		return "missing"
	case samples[0].Stale(time.Now()):
		return "stale"
	default:
		return "fresh"
	}
}

func startMeasuredMonitor(ctx context.Context, store api.LatestStore, devices []string, report func(string, string)) func() {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	for _, device := range devices {
		workers.Go(func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			previous := ""
			for {
				state := measuredState(ctx, store, device)
				if ctx.Err() != nil {
					return
				}
				report(device, state)
				if state != previous {
					level := slog.LevelWarn
					if state == "fresh" {
						level = slog.LevelInfo
					}
					slog.Log(ctx, level, "measured freshness", "device_id", device, "state", state)
					previous = state
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	return func() {
		cancel()
		workers.Wait()
	}
}

func (t telemetry) measured(device, state string) {
	if t.metrics == nil {
		return
	}
	// Send every series on every check, including zeros on recovery.
	for _, name := range []string{"fresh", "missing", "stale", "read_error"} {
		value := 0.0
		if state == name {
			value = 1
		}
		_ = t.metrics.Gauge("measured.state", value, []string{"device_id:" + device, "state:" + name}, 1)
	}
}
