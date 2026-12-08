package api

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/dataflow-poc/workflow-go/internal/activities"
	"github.com/dataflow-poc/workflow-go/internal/codec"
	"github.com/dataflow-poc/workflow-go/internal/config"
	"github.com/dataflow-poc/workflow-go/internal/connectors"
	"github.com/dataflow-poc/workflow-go/internal/database"
	"github.com/dataflow-poc/workflow-go/internal/objectstore"
	"github.com/dataflow-poc/workflow-go/internal/security"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.temporal.io/sdk/client"
)

type Server struct {
	Config   config.Config
	DB       *database.DB
	Redis    *redis.Client
	Temporal map[string]client.Client
	HTTP     *http.Client
	// SafeHTTP is the shared client for outbound requests to tenant-supplied
	// endpoints (currently: the HTTP connector-instance test-connection
	// check). It enforces HTTPS and re-validates the resolved IP against the
	// private/metadata denylist at dial time.
	SafeHTTP   *http.Client
	Registry   *prometheus.Registry
	Payloads   *activities.Payloads
	Connectors *connectors.Registry
	Requests   *prometheus.CounterVec
	Durations  *prometheus.HistogramVec
	// RetentionLastSuccess is the Unix time of this replica's last purge;
	// alert when the newest across replicas is older than a day or two.
	RetentionLastSuccess prometheus.Gauge
	RetentionFailures    prometheus.Counter
	// EventsDeadLettered counts pipeline events moved to the dead-letter stream.
	EventsDeadLettered prometheus.Counter
}

func New(ctx context.Context, cfg config.Config) (*Server, error) {
	db, err := database.Open(ctx, cfg.AppDatabaseURL)
	if err != nil {
		return nil, err
	}
	if err := checkRLSRole(ctx, db, cfg.Production); err != nil {
		db.Close()
		return nil, err
	}
	redisOptions, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		db.Close()
		return nil, err
	}
	dataConverter, err := codec.NewDataConverterFromEnv()
	if err != nil {
		db.Close()
		return nil, err
	}
	temporalClients := map[string]client.Client{}
	for _, namespace := range []string{"test", "prod"} {
		value, dialErr := client.Dial(client.Options{HostPort: cfg.TemporalAddress, Namespace: namespace, DataConverter: dataConverter})
		if dialErr != nil {
			for _, opened := range temporalClients {
				opened.Close()
			}
			db.Close()
			return nil, dialErr
		}
		temporalClients[namespace] = value
	}
	store, err := objectstore.New(ctx, objectstore.Config{Bucket: cfg.PayloadBucket, Region: cfg.PayloadRegion, Endpoint: cfg.PayloadEndpoint, ForcePathStyle: cfg.PayloadForcePathStyle, AccessKeyID: cfg.PayloadAccessKeyID, SecretAccessKey: cfg.PayloadSecretAccessKey})
	if err != nil {
		for _, opened := range temporalClients {
			opened.Close()
		}
		db.Close()
		return nil, err
	}
	platformKey, err := activities.DecodePlatformKey(cfg.TemporalPayloadEncryptionKey)
	if err != nil {
		for _, opened := range temporalClients {
			opened.Close()
		}
		db.Close()
		return nil, err
	}
	registry := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dataflow_http_requests_total", Help: "HTTP requests handled by the API."}, []string{"method", "status"})
	durations := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "dataflow_http_request_duration_seconds", Help: "API request latency.", Buckets: prometheus.DefBuckets}, []string{"method"})
	retentionLastSuccess := prometheus.NewGauge(prometheus.GaugeOpts{Name: "dataflow_data_retention_last_success_timestamp_seconds", Help: "Unix time of the last successful data retention purge by this API replica (0 until one runs)."})
	retentionFailures := prometheus.NewCounter(prometheus.CounterOpts{Name: "dataflow_data_retention_failures_total", Help: "Data retention purges that failed."})
	deadLettered := prometheus.NewCounter(prometheus.CounterOpts{Name: "dataflow_pipeline_events_dead_lettered_total", Help: "Pipeline events moved to dataflow:pipeline-events:dead after repeated delivery failures."})
	registry.MustRegister(requests, durations, retentionLastSuccess, retentionFailures, deadLettered)
	return &Server{
		Config: cfg, DB: db, Redis: redis.NewClient(redisOptions), Temporal: temporalClients,
		HTTP: &http.Client{Timeout: 30 * time.Second}, SafeHTTP: security.NewHTTPClient(30 * time.Second), Registry: registry, Requests: requests, Durations: durations,
		RetentionLastSuccess: retentionLastSuccess, RetentionFailures: retentionFailures, EventsDeadLettered: deadLettered,
		Payloads:   &activities.Payloads{DB: db, Store: store, PlatformKey: platformKey, MaxPayloadBytes: cfg.MaxPayloadBytes},
		Connectors: connectors.Load(cfg.ConnectorsDir),
	}, nil
}

func (s *Server) Close() {
	for _, temporalClient := range s.Temporal {
		temporalClient.Close()
	}
	_ = s.Redis.Close()
	s.DB.Close()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.Registry, promhttp.HandlerOpts{}))

	s.registerAuth(mux)
	s.registerTriggers(mux)
	s.registerBillingWebhook(mux)
	mux.HandleFunc("GET /api/analytics/shared/{token}", handle(s.analyticsShared))
	// OAuth providers redirect without an API bearer token. The single-use state
	// nonce carries and validates the tenant/user identity for these callbacks.
	mux.HandleFunc("GET /api/connectors/google/callback", handle(s.googleConnectorCallback))
	mux.HandleFunc("GET /api/connectors/microsoft/callback", handle(s.microsoftConnectorCallback))
	mux.HandleFunc("GET /api/connectors/zendesk/callback", handle(s.zendeskCallback))

	private := http.NewServeMux()
	s.registerEdition(private)
	s.registerAlerts(private)
	s.registerTeam(private)
	s.registerPipelines(private)
	s.registerLineageRuntime(private)
	s.registerExecutions(private)
	s.registerConnectors(private)
	s.registerAnalytics(private)
	s.registerAI(private)
	s.registerBilling(private)
	mux.Handle("/api/", s.protected(private))
	return s.writeDeadlines(s.metrics(middleware(mux)))
}

func (s *Server) metrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		started := time.Now()
		next.ServeHTTP(writer, r)
		s.Requests.WithLabelValues(r.Method, fmt.Sprint(writer.status)).Inc()
		s.Durations.WithLabelValues(r.Method).Observe(time.Since(started).Seconds())
	})
}

func (s *Server) StartBackground(ctx context.Context) {
	go s.dataRetention(ctx)
	go s.backfillDispatcher(ctx)
	go s.assetEventSubscriber(ctx)
}

// dataRetention purges database rows past their configured retention window:
// a few minutes after startup, then daily. Waiting for the first 24h tick
// meant API pods replaced by deploys or restarts more often never purged.
// The Redis stream is intentionally excluded: successful entries are already
// XACKed and deleted, while trimming a backlog could drop undelivered events.
func (s *Server) dataRetention(ctx context.Context) {
	timer := time.NewTimer(retentionStartDelay())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.purgeAgedData(ctx)
			timer.Reset(24 * time.Hour)
		}
	}
}

// retentionStartDelay spreads the first purge over 1-5 minutes after startup,
// so a rollout does not start every replica's purge at once.
func retentionStartDelay() time.Duration {
	return time.Minute + time.Duration(rand.Int64N(int64(4*time.Minute)))
}

// retentionLockKey keeps one purge running at a time across API replicas.
const retentionLockKey int64 = 0x7075726765 // "purge"

// purgeAgedData runs public.purge_aged_data unless another replica is already
// purging, and reports whether it purged.
func (s *Server) purgeAgedData(ctx context.Context) bool {
	conn, err := s.DB.Pool.Acquire(ctx)
	if err != nil {
		s.retentionFailed(err)
		return false
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, retentionLockKey).Scan(&locked); err != nil {
		s.retentionFailed(err)
		return false
	}
	if !locked {
		slog.Info("data retention purge skipped: another replica is purging")
		return false
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, retentionLockKey)
	}()
	started := time.Now()
	_, err = conn.Exec(ctx, `SELECT public.purge_aged_data($1,$2,$3,$4,$5)`,
		s.Config.AuditRetentionDays,
		s.Config.ExecutionRetentionDays,
		s.Config.NodeRunRetentionDays,
		s.Config.PayloadRetentionDays,
		s.Config.OutboxRetentionDays,
	)
	if err != nil {
		s.retentionFailed(err)
		return false
	}
	if s.RetentionLastSuccess != nil {
		s.RetentionLastSuccess.SetToCurrentTime()
	}
	slog.Info("data retention purge finished", "duration", time.Since(started).Round(time.Millisecond).String())
	return true
}

func (s *Server) retentionFailed(err error) {
	if s.RetentionFailures != nil {
		s.RetentionFailures.Inc()
	}
	slog.Error("data retention purge failed", "error", err)
}

// checkRLSRole makes sure the API's database role is subject to row-level
// security. A superuser or BYPASSRLS role (e.g. APP_DATABASE_URL unset, so it
// falls back to DATABASE_URL) silently removes tenant isolation: production
// refuses to start, development logs a warning.
func checkRLSRole(ctx context.Context, db *database.DB, production bool) error {
	var role string
	var bypass bool
	if err := db.Pool.QueryRow(ctx, `SELECT current_user, rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user`).Scan(&role, &bypass); err != nil {
		return fmt.Errorf("check database role: %w", err)
	}
	if !bypass {
		return nil
	}
	problem := fmt.Sprintf("API database role %q bypasses row-level security; set APP_DATABASE_URL to the dataflow_app role", role)
	if production {
		return fmt.Errorf("refusing to start in production: %s", problem)
	}
	slog.Warn("tenant isolation is not enforced", "problem", problem)
	return nil
}
