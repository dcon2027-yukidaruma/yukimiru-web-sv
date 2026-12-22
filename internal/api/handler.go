package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

const maxBody = 256 << 10

type Reporter interface {
	Error(error)
	Request(string, int, time.Duration)
}

type ServiceMode string

const (
	ServiceCombined ServiceMode = "combined"
	ServiceAPI      ServiceMode = "api"
	ServiceRealtime ServiceMode = "realtime"
)

const RealtimeServiceHeader = "X-Yukimiru-Realtime-Service"

type Server struct {
	Mode          ServiceMode
	Store         Store
	Cache         CandidateCache
	Weather       *WeatherService
	Origins       []string
	IngestToken   string
	Now           func() time.Time
	Reporter      Reporter
	StreamDone    <-chan struct{}
	RealtimeReady func() bool
	Realtime      interface {
		http.Handler
		Publish(Dashboard)
	}
	eventsHub        *eventHub
	relay            *readingRelay
	historyCache     *redis.Client
	historyFlights   *singleflight.Group
	dashboardFlights *singleflight.Group
	dashboardCache   *responseCache[selection, []byte]
	historyResponses *responseCache[string, map[string]any]
	historyWaiting   chan struct{}
	historySlots     chan struct{}
}

func (server Server) Handler() http.Handler {
	return server.HandlerWithRedis(context.Background(), nil)
}

// HandlerWithRedis starts one optional Pub/Sub relay for all local SSE and
// Realtime consumers. The caller owns the Redis client and the server context.
func (server Server) HandlerWithRedis(ctx context.Context, client *redis.Client) http.Handler {
	if server.Mode != ServiceAPI {
		server.eventsHub = newEventHub()
	}
	server.historyCache = client
	server.historyFlights = new(singleflight.Group)
	server.dashboardFlights = new(singleflight.Group)
	server.dashboardCache = newResponseCache[selection, []byte](time.Second)
	server.historyResponses = newResponseCache[string, map[string]any](2 * time.Second)
	server.historyWaiting = make(chan struct{}, 64)
	server.historySlots = make(chan struct{}, maxConcurrentHistory)
	if client != nil {
		server.relay = newReadingRelay(client)
		if server.Mode != ServiceRealtime {
			go server.relay.publish(ctx, client)
		}
		if server.Mode != ServiceAPI {
			go server.receiveReadings(ctx, client)
		}
	}
	mux := http.NewServeMux()
	if server.Mode == ServiceRealtime {
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
			if client == nil || !server.relay.subscribed.Load() || client.Ping(r.Context()).Err() != nil ||
				(server.RealtimeReady != nil && !server.RealtimeReady()) {
				fail(w, http.StatusServiceUnavailable, "realtime service is not ready")
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		})
	} else {
		mux.HandleFunc("GET /healthz", server.health)
		mux.HandleFunc("POST /api/v1/readings", server.ingest)
		mux.HandleFunc("GET /api/v1/dashboard", server.dashboard)
		mux.HandleFunc("GET /api/v1/history", server.history)
		mux.HandleFunc("GET /api/v1/history/view", server.historyView)
		mux.HandleFunc("GET /api/v1/weather", server.weather)
	}
	if server.Mode != ServiceAPI {
		mux.HandleFunc("GET /api/v1/events", server.events)
		if server.Realtime != nil {
			mux.Handle("POST /api/v1/realtime/", server.Realtime)
		}
	}
	return server.middleware(mux)
}

func (server Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		recorder := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if recover() != nil {
				err := errors.New("unexpected HTTP handler panic")
				slog.Error(err.Error(), "stack", string(debug.Stack()))
				if server.Reporter != nil {
					server.Reporter.Error(err)
				}
				if !recorder.committed {
					fail(recorder, http.StatusInternalServerError, "unexpected server error")
				}
			}
			if server.Reporter != nil {
				server.Reporter.Request(r.Pattern, recorder.status, time.Since(start))
			}
		}()
		if server.Mode == ServiceRealtime {
			w.Header().Set(RealtimeServiceHeader, "realtime")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		for _, allowed := range server.Origins {
			if origin != "" && origin == allowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
				w.Header().Set("Access-Control-Max-Age", "600")
				w.Header().Set("Access-Control-Expose-Headers", "Retry-After")
				break
			}
		}
		if r.Method == "OPTIONS" {
			recorder.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(recorder, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status    int
	committed bool
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusWriter) WriteHeader(code int) {
	if w.committed {
		return
	}
	w.committed = true
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("write response", "error", err)
	}
}

func fail(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

func (server Server) storageError(w http.ResponseWriter, operation string, err error) {
	const message = "storage operation failed"
	backend, cause := storageBackend(server.Store), storageCause(err)
	slog.Error(message, "operation", operation, "backend", backend, "cause", cause)
	if server.Reporter != nil {
		// Never wrap the original error. Reporters can inspect the entire chain.
		server.Reporter.Error(fmt.Errorf(message+" operation=%s backend=%s cause=%s", operation, backend, cause))
	}
	fail(w, http.StatusServiceUnavailable, "storage is unavailable")
}

func (server Server) health(w http.ResponseWriter, r *http.Request) {
	if err := server.Store.Ping(r.Context()); err != nil {
		server.storageError(w, "ping", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (server Server) ingest(w http.ResponseWriter, r *http.Request) {
	if server.IngestToken != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+server.IngestToken)) != 1 {
		fail(w, http.StatusUnauthorized, "invalid ingest token")
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	decoder.DisallowUnknownFields()
	var sample Sample
	if err := decoder.Decode(&sample); err != nil {
		fail(w, http.StatusBadRequest, "invalid sample JSON")
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		fail(w, http.StatusBadRequest, "expected one JSON document")
		return
	}
	if err := sample.validate(server.Now()); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := server.Store.Save(r.Context(), sample); err != nil {
		if errors.Is(err, ErrConflict) {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		server.storageError(w, "save", err)
		return
	}
	server.dashboardCache.invalidate(selection{sample.DeviceID, sample.Source})
	server.historyResponses.clear()
	server.deliverReading(sample)
	if server.relay != nil {
		server.relay.enqueue(sample)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func requestedSelection(r *http.Request) selection {
	device, source := r.URL.Query().Get("device_id"), r.URL.Query().Get("source")
	if device == "" {
		device = DefaultDevice
	}
	if source == "" {
		source = SourceSimulation
	}
	return selection{device: device, source: source}
}

func (server Server) dashboard(w http.ResponseWriter, r *http.Request) {
	current := requestedSelection(r)
	if err := ValidateSelection(current.device, current.source); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	latestOnly := r.URL.Query().Get("history") == "0"
	read := func(ctx context.Context) (Dashboard, error) {
		reader := server.Store.History
		if store, ok := server.Store.(LatestStore); latestOnly && ok {
			reader = store.Latest
		}
		samples, err := reader(ctx, current.device, current.source)
		if err != nil {
			return Dashboard{}, err
		}
		now := server.Now()
		dashboard := buildDashboard(current.device, current.source, samples, now)
		if latestOnly {
			dashboard.History = []Sample{}
		}
		dashboard.Candidates = cachedCandidates(ctx, server.Cache, dashboard, now)
		dashboard.CandidateRevision = CandidateRevision(dashboard.Candidates)
		return dashboard, nil
	}
	if latestOnly {
		cacheEnabled := r.URL.Query().Get("cache") == "1"
		key := current.device + ":" + current.source
		if cacheEnabled {
			key += ":cached"
		}
		result, err, _ := server.dashboardFlights.Do(key, func() (any, error) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			var generation uint64
			if cacheEnabled {
				body, version, found := server.dashboardCache.get(current)
				if found {
					return body, nil
				}
				generation = version
			}
			dashboard, err := read(ctx)
			if err != nil {
				return nil, err
			}
			body, err := json.Marshal(dashboard)
			if err == nil && cacheEnabled {
				server.dashboardCache.put(current, generation, body, len(body))
			}
			return body, err
		})
		if err != nil {
			server.storageError(w, "history", err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(result.([]byte)); err != nil {
			slog.Error("write response", "error", err)
		}
		return
	}
	dashboard, err := read(r.Context())
	if err != nil {
		server.storageError(w, "history", err)
		return
	}
	writeJSON(w, http.StatusOK, dashboard)
}
