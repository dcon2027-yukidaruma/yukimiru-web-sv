package cloudflare

import (
	"sync"
	"sync/atomic"
	"time"
)

type deliveryCounters struct {
	sent, failed, notConnected, noChannel, queueFull, staleQueue, backpressure atomic.Int64
}

type countSink interface {
	Count(name string, value int64, tags []string, rate float64) error
}

func (d *deliveryCounters) flush(sink countSink) {
	emit := func(counter *atomic.Int64, tags ...string) {
		if n := counter.Swap(0); n > 0 && sink.Count("realtime.publications", n, tags, 1) != nil {
			counter.Add(n)
		}
	}
	emit(&d.sent, "result:sent")
	emit(&d.failed, "result:failed", "reason:send_error")
	emit(&d.notConnected, "result:skipped", "reason:not_connected")
	emit(&d.noChannel, "result:skipped", "reason:no_channel")
	emit(&d.queueFull, "result:skipped", "reason:queue_full")
	emit(&d.staleQueue, "result:skipped", "reason:stale_queue")
	emit(&d.backpressure, "result:skipped", "reason:backpressure")
}

type signalingCounters struct {
	offered, completed, busy, unavailable atomic.Int64
}

func (s *signalingCounters) flush(sink countSink) {
	for name, counter := range map[string]*atomic.Int64{"offered": &s.offered, "completed": &s.completed, "busy": &s.busy, "unavailable": &s.unavailable} {
		if n := counter.Swap(0); n > 0 && sink.Count("realtime.signaling", n, []string{"result:" + name}, 1) != nil {
			counter.Add(n)
		}
	}
}

// StartDeliveryMetrics keeps metric I/O off both the ingest and publication paths.
// Call the returned function before closing the sink to flush remaining counts.
func (rtc *Realtime) StartDeliveryMetrics(sink countSink) func() {
	stop := make(chan struct{})
	var worker sync.WaitGroup
	worker.Go(func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				rtc.deliveries.flush(sink)
				rtc.signaling.flush(sink)
			case <-stop:
				rtc.deliveries.flush(sink)
				rtc.signaling.flush(sink)
				return
			}
		}
	})
	return func() {
		close(stop)
		worker.Wait()
	}
}
