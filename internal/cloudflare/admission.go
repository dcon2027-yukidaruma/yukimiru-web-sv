package cloudflare

import (
	"sync"
	"time"
)

// Give rejected sessions staggered retry hints instead of waking every client
// together. This is a bounded estimate of when admission capacity may be free;
// actual requests must still pass the token bucket and concurrency checks.
type admissionSchedule struct {
	mu   sync.Mutex
	next time.Time
}

func (schedule *admissionSchedule) retryAfter(now time.Time) int {
	schedule.mu.Lock()
	defer schedule.mu.Unlock()
	earliest := now.Add(2 * time.Second)
	latest := now.Add(60 * time.Second)
	if schedule.next.Before(earliest) {
		schedule.next = earliest
	}
	if schedule.next.After(latest) {
		schedule.next = latest
	}
	delay := schedule.next.Sub(now)
	schedule.next = schedule.next.Add(time.Second / admissionsPerSecond)
	return int((delay + time.Second - 1) / time.Second)
}
