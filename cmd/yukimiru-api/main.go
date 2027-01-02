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
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/cloudflare"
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

func openMaria() (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(os.Getenv("DATABASE_DSN"))
	if err != nil {
		return nil, err
	}
	if cfg.DBName == "" {
		return nil, errors.New("DATABASE_DSN must define a MariaDB database")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 10 * time.Second
	cfg.WriteTimeout = 10 * time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

func configuredR2() (*cloudflare.R2Store, error) {
	backend := os.Getenv("READINGS_BACKEND")
	if backend != "" && backend != "r2" && backend != "mariadb" {
		return nil, errors.New("READINGS_BACKEND must be r2 or mariadb")
	}
	endpoint, bucket := os.Getenv("R2_ENDPOINT"), os.Getenv("R2_BUCKET")
	accessKey, secretKey := os.Getenv("R2_ACCESS_KEY_ID"), os.Getenv("R2_SECRET_ACCESS_KEY")
	// A missing selector keeps older deployments and local development working.
	if backend != "r2" && endpoint == "" && bucket == "" && accessKey == "" && secretKey == "" {
		return nil, nil
	}
	if backend == "mariadb" {
		return nil, errors.New("R2 settings conflict with READINGS_BACKEND=mariadb")
	}
	for _, value := range []string{endpoint, bucket, accessKey, secretKey} {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("all four R2 settings are required")
		}
	}
	return cloudflare.NewR2Store(endpoint, bucket, accessKey, secretKey), nil
}

func configureSignaling(rtc *cloudflare.Realtime, client *redis.Client) error {
	switch env("REALTIME_SIGNALING_STORE", "memory") {
	case "memory":
	case "redis":
		if client == nil {
			return errors.New("REDIS_URL is required for shared Realtime signaling")
		}
		rtc.ShareSignaling(client)
	default:
		return errors.New("REALTIME_SIGNALING_STORE must be memory or redis")
	}
	return nil
}

func migrate(ctx context.Context) error {
	target, err := configuredR2()
	if err != nil {
		return err
	}
	if target == nil {
		return errors.New("R2 configuration is required for migration")
	}
	db, err := openMaria()
	if err != nil {
		return err
	}
	defer db.Close()
	count, err := cloudflare.MigrateReadings(ctx, api.MariaStore{DB: db}, target)
	if err != nil {
		return fmt.Errorf("migration stopped after %d rows: %w", count, err)
	}
	slog.Info("R2 migration completed", "rows", count)
	return nil
}

func restore(ctx context.Context) error {
	source, err := configuredR2()
	if err != nil {
		return err
	}
	if source == nil {
		return errors.New("R2 configuration is required for restore")
	}
	db, err := openMaria()
	if err != nil {
		return err
	}
	defer db.Close()
	counts, err := cloudflare.RestoreReadings(ctx, source, api.MariaStore{DB: db})
	if err != nil {
		if errors.Is(err, api.ErrConflict) {
			return errors.New("MariaDB restore stopped at a conflicting observation")
		}
		return errors.New("MariaDB restore stopped before all R2 readings could be verified")
	}
	if len(counts) == 0 {
		return errors.New("R2 restore found no readings")
	}
	for _, count := range counts {
		var stored int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM readings WHERE device_id = ? AND source = ?", count.DeviceID, count.Source).Scan(&stored); err != nil || stored < count.Rows {
			return errors.New("MariaDB restore count verification failed")
		}
		slog.Info("verified readings in MariaDB", "device", count.DeviceID, "source", count.Source, "r2_rows", count.Rows, "mariadb_rows", stored)
	}
	slog.Info("MariaDB restore completed", "selections", len(counts))
	return nil
}

func serviceMode() (api.ServiceMode, error) {
	mode := api.ServiceMode(env("YUKIMIRU_SERVICE_MODE", string(api.ServiceCombined)))
	switch mode {
	case api.ServiceCombined, api.ServiceAPI, api.ServiceRealtime:
		return mode, nil
	default:
		return "", errors.New("YUKIMIRU_SERVICE_MODE must be combined, api or realtime")
	}
}

func run() (runError error) {
	mode, err := serviceMode()
	if err != nil {
		return err
	}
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

	var store interface {
		api.Store
		api.LatestStore
	}
	if mode != api.ServiceRealtime {
		r2, err := configuredR2()
		if err != nil {
			return err
		}
		if r2 != nil {
			store = r2
		} else {
			db, err := openMaria()
			if err != nil {
				return err
			}
			defer db.Close()
			store = api.MariaStore{DB: db}
		}
	}

	var cache api.CandidateCache
	var redisClient *redis.Client
	if addr := os.Getenv("REDIS_URL"); addr != "" {
		options, err := redis.ParseURL(addr)
		if err != nil {
			return err
		}
		options.DialTimeout = 500 * time.Millisecond
		options.ReadTimeout = 500 * time.Millisecond
		options.WriteTimeout = 500 * time.Millisecond
		redisClient = redis.NewClient(options)
		defer redisClient.Close()
		cache = api.RedisCache{Client: redisClient}
	}
	if mode != api.ServiceCombined && redisClient == nil {
		return errors.New("REDIS_URL is required for separated API and realtime services")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	serverAPI := api.Server{
		Mode: mode, Store: store, Cache: cache, Origins: strings.Split(os.Getenv("CORS_ORIGINS"), ","),
		IngestToken: os.Getenv("INGEST_TOKEN"), Now: time.Now, Reporter: reporting,
		StreamDone: ctx.Done(), Weather: api.NewWeatherService(),
		CameraSnowEstimateFile: os.Getenv("CAMERA_SNOW_ESTIMATE_FILE"),
	}
	if baseURL := os.Getenv("SNOWFALL_PREDICTION_URL"); baseURL != "" && mode != api.ServiceRealtime {
		serverAPI.SnowRemoval, err = api.NewSnowRemovalService(baseURL)
		if err != nil {
			return err
		}
	}
	appID, appSecret := os.Getenv("REALTIME_APP_ID"), os.Getenv("REALTIME_APP_SECRET")
	if mode != api.ServiceAPI && (appID != "" || appSecret != "") {
		if appID == "" || appSecret == "" {
			return errors.New("Realtime App ID and Secret are both required")
		}
		realtime := cloudflare.NewRealtime(appID, appSecret)
		if err := configureSignaling(realtime, redisClient); err != nil {
			return err
		}
		if reporting.metrics != nil {
			stopMetrics := realtime.StartDeliveryMetrics(reporting.metrics)
			defer stopMetrics()
		}
		serverAPI.Realtime = realtime
		serverAPI.RealtimeReady = realtime.Ready
		go realtime.Run(ctx)
	}
	server := &http.Server{
		Addr: env("LISTEN_ADDR", ":8080"), Handler: serverAPI.HandlerWithRedis(ctx, redisClient),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 45 * time.Second,
		IdleTimeout: 60 * time.Second,
	}
	if mode != api.ServiceRealtime {
		devices, err := monitoredDevices(os.Getenv("MONITORED_DEVICES"))
		if err != nil {
			return err
		}
		stopMonitoring := startMeasuredMonitor(ctx, store, devices, reporting.measured)
		defer stopMonitoring()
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
	var err error
	if len(os.Args) == 2 && (os.Args[1] == "migrate-readings" || os.Args[1] == "restore-readings") {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if os.Args[1] == "restore-readings" {
			err = restore(ctx)
		} else {
			err = migrate(ctx)
		}
	} else {
		err = run()
	}
	if err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
