package cloudflare

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	maxPending   = 4096
	establishing = "establishing"
	offered      = "offered"
	answering    = "answering"
	answered     = "answered"
)

var errInvalidSession = errors.New("invalid signaling session")
var errSignalingCapacity = errors.New("too many pending sessions")

type signalingSession struct {
	token, id, source, publisher string
	expires                      time.Time
	phase                        string
}

// ShareSignaling enables cross-instance handoff. Configure before serving requests.
func (rtc *Realtime) ShareSignaling(client *redis.Client) {
	rtc.shared = client
}

// advance performs one compare-and-swap. An empty phase represents an absent
// session. In-flight SFU operations have their own phases to exclude duplicates.
func (rtc *Realtime) advance(ctx context.Context, s signalingSession, from, to string) (signalingSession, error) {
	rtc.mu.Lock()
	if s.publisher != rtc.publisher {
		rtc.mu.Unlock()
		return s, errors.New("publisher changed")
	}
	if rtc.shared != nil {
		rtc.mu.Unlock()
		return rtc.advanceShared(ctx, s, from, to)
	}
	defer rtc.mu.Unlock()
	now := time.Now()
	if from == "" && (!now.Before(rtc.nextCleanup) || len(rtc.pending) >= maxPending) {
		for token, pending := range rtc.pending {
			if !now.Before(pending.expires) || pending.publisher != rtc.publisher {
				delete(rtc.pending, token)
			}
		}
		rtc.nextCleanup = now.Add(time.Second)
	}
	pending := rtc.pending[s.token]
	if pending.phase != "" && (!now.Before(pending.expires) || pending.publisher != rtc.publisher) {
		delete(rtc.pending, s.token)
		pending = signalingSession{}
	}
	if pending.phase != from {
		return s, errInvalidSession
	}
	if from == "" {
		if len(rtc.pending) >= maxPending {
			return s, errSignalingCapacity
		}
		pending = s
		pending.expires = now.Add(signalingTimeout)
	}
	if s.id != "" {
		pending.id = s.id
	}
	pending.phase = to
	if to == "" {
		delete(rtc.pending, s.token)
	} else {
		rtc.pending[s.token] = pending
	}
	return pending, nil
}

// Release a failed reservation even when the client disconnected while the
// SFU request was in progress and canceled the original request context.
func (rtc *Realtime) releaseSignaling(ctx context.Context, session signalingSession, phases ...string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	for _, phase := range phases {
		if _, err := rtc.advance(cleanup, session, phase, ""); err == nil {
			return
		}
	}
}

// The sorted set bounds outstanding offers across replicas, including SFU
// setup. Only reservation sets the session's TTL. Use Redis time for all nodes.
var advanceSignaling = redis.NewScript(`
local sessions, key = KEYS[1], KEYS[2]
local from, to, source, id = ARGV[1], ARGV[2], ARGV[3], ARGV[4]
if (redis.call('HGET', key, 'phase') or '') ~= from then return nil end
if from == '' then
    local clock = redis.call('TIME')
    local now = clock[1] * 1000 + math.floor(clock[2] / 1000)
    local ttl, limit = tonumber(ARGV[5]), tonumber(ARGV[6])
    redis.call('ZREMRANGEBYSCORE', sessions, '-inf', now)
    if redis.call('ZCARD', sessions) >= limit then
        return {'capacity'}
    end
    redis.call('ZADD', sessions, now + ttl, key)
    redis.call('PEXPIRE', sessions, ttl)
    redis.call('HSET', key, 'source', source, 'id', '')
    redis.call('PEXPIRE', key, ttl)
end
if id ~= '' then redis.call('HSET', key, 'id', id) end
local session = redis.call('HMGET', key, 'id', 'source')
if to == '' then
    redis.call('DEL', key)
    redis.call('ZREM', sessions, key)
else
    redis.call('HSET', key, 'phase', to)
end
return session
`)

func (rtc *Realtime) advanceShared(ctx context.Context, s signalingSession, from, to string) (signalingSession, error) {
	// Scope keys to the SFU app and keep bearer tokens out of Redis logs.
	key := "yukimiru:signaling:v1:{" + rtc.base + "}"
	keys := []string{key, fmt.Sprintf("%s:%x", key, sha256.Sum256([]byte(s.token)))}
	values, err := advanceSignaling.Run(ctx, rtc.shared, keys, from, to, s.source, s.id, signalingTimeout.Milliseconds(), maxPending).StringSlice()
	if errors.Is(err, redis.Nil) {
		return s, errInvalidSession
	}
	if err != nil {
		return s, err
	}
	if len(values) == 1 && values[0] == "capacity" {
		return s, errSignalingCapacity
	}
	if len(values) != 2 || values[1] == "" || ((from == offered || from == answered) && values[0] == "") {
		return s, errors.New("incomplete shared signaling state")
	}
	// Only the viewer transport belongs to the session. Subscribe to the
	// publisher on the node handling /channel, even if the first node stopped.
	s.id, s.source = values[0], values[1]
	return s, nil
}
