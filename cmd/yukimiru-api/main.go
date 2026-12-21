package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
	"github.com/getsentry/sentry-go"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

type telemetry struct{ metrics *statsd.Client }

func (t telemetry) Error(err error) {
	sentry.CaptureException(err)
}

func (t telemetry) Request(route string, status int, elapsed time.Duration) {
	if t.metrics == nil {
		return
	}
	tags := []string{"route:" + strings.ReplaceAll(route, " ", "_")}
	_ = t.metrics.Incr("http.requests", tags, 1)
	_ = t.metrics.Timing("http.duration", elapsed, tags, 1)
	if status >= 500 {
		_ = t.metrics.Incr("http.errors", tags, 1)
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func run() (runError error) {
	if err := sentry.Init(sentry.ClientOptions{
		Dsn: os.Getenv("SENTRY_DSN"), Environment: env("DD_ENV", "development"),
		Release: os.Getenv("DD_VERSION"), SendDefaultPII: false,
	}); err != nil {
		return err
	}
	defer func() {
		if runError != nil {
			sentry.CaptureException(fmt.Errorf("server startup or shutdown failed (%T)", runError))
		}
		sentry.Flush(2 * time.Second)
	}()
	var reporting telemetry
	if host := os.Getenv("DD_AGENT_HOST"); host != "" {
		metrics, err := statsd.New(net.JoinHostPort(host, env("DD_DOGSTATSD_PORT", "8125")),
			statsd.WithNamespace("yukimiru.api."),
			statsd.WithTags([]string{"env:" + env("DD_ENV", "development"), "service:" + env("DD_SERVICE", "yukimiru-api"), "version:" + env("DD_VERSION", "local")}))
		if err != nil {
			return err
		}
		defer metrics.Close()
		reporting.metrics = metrics
	}

	cfg, err := mysql.ParseDSN(os.Getenv("DATABASE_DSN"))
	if err != nil {
		return err
	}
	if cfg.DBName == "" {
		return errors.New("DATABASE_DSN must define a MariaDB database")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 10 * time.Second
	cfg.WriteTimeout = 10 * time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	var cache api.CandidateCache
	if addr := os.Getenv("REDIS_URL"); addr != "" {
		options, err := redis.ParseURL(addr)
		if err != nil {
			return err
		}
		options.DialTimeout = 500 * time.Millisecond
		options.ReadTimeout = 500 * time.Millisecond
		options.WriteTimeout = 500 * time.Millisecond
		redisClient := redis.NewClient(options)
		defer redisClient.Close()
		cache = api.RedisCache{Client: redisClient}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	serverAPI := api.Server{
		Store: api.MariaStore{DB: db}, Cache: cache, Origins: strings.Split(os.Getenv("CORS_ORIGINS"), ","),
		IngestToken: os.Getenv("INGEST_TOKEN"), Now: time.Now, Reporter: reporting,
		StreamDone: ctx.Done(), Weather: api.NewWeatherService(),
	}
	server := &http.Server{
		Addr: env("LISTEN_ADDR", ":8080"), Handler: serverAPI.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second,
		IdleTimeout: 60 * time.Second,
	}
	done := make(chan error, 1)
	go func() {
		slog.Info("listening", "address", server.Addr)
		done <- server.ListenAndServe()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
