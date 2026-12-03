package observability

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

var (
	metricsMu            sync.Mutex
	promRegistry         *prometheus.Registry
	dbStatsRegs          []metric.Registration
	dbCollectors         []prometheus.Collector
	outboxQueueCollector prometheus.Collector
	httpRequests         *prometheus.CounterVec
	httpDuration         *prometheus.HistogramVec
	httpInFlight         prometheus.Gauge
	outboxPub            prometheus.Counter
	outboxFail           prometheus.Counter
	outboxDead           prometheus.Counter
	outboxDrain          prometheus.Histogram
	metricsInited        bool
)

func initMetricsLocked() {
	if metricsInited {
		return
	}
	promRegistry = prometheus.NewRegistry()
	promRegistry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	httpRequests = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "ifritah_http_requests_total",
			Help: "Total number of HTTP requests handled by the API.",
		},
		[]string{"method", "route", "status_class"},
	)
	httpDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "ifritah_http_request_duration_seconds",
			Help:    "HTTP request latency distribution in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "route", "status_class"},
	)
	httpInFlight = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "ifritah_http_requests_in_flight",
			Help: "Current number of in-flight HTTP requests.",
		},
	)
	outboxPub = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "ifritah_outbox_events_published_total",
			Help: "Total number of outbox events successfully published to NATS JetStream.",
		},
	)
	outboxFail = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "ifritah_outbox_events_failed_total",
			Help: "Total number of failed outbox publish attempts.",
		},
	)
	outboxDead = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "ifritah_outbox_events_dead_lettered_total",
			Help: "Total number of outbox events moved to dead_letter.",
		},
	)
	outboxDrain = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "ifritah_outbox_drain_duration_seconds",
			Help:    "Duration of outbox DrainOnce cycles in seconds.",
			Buckets: prometheus.DefBuckets,
		},
	)

	promRegistry.MustRegister(
		httpRequests,
		httpDuration,
		httpInFlight,
		outboxPub,
		outboxFail,
		outboxDead,
		outboxDrain,
	)
	metricsInited = true
}

// Registry returns the dedicated Prometheus registry for the service.
func Registry() *prometheus.Registry {
	metricsMu.Lock()
	defer metricsMu.Unlock()
	initMetricsLocked()
	return promRegistry
}

// RegisterDBStats registers both OTel sql.DBStats metrics (via otelsql) and the
// Prometheus sql.DBStats collector for db. Safe to call once per *sql.DB handle.
func RegisterDBStats(db *sql.DB, dbName string) error {
	if db == nil {
		return nil
	}
	if dbName == "" {
		dbName = DefaultDBName()
	}
	if dbName == "" {
		dbName = "default"
	}

	metricsMu.Lock()
	defer metricsMu.Unlock()
	initMetricsLocked()

	collector := collectors.NewDBStatsCollector(db, dbName)
	if err := promRegistry.Register(collector); err != nil {
		if _, already := err.(prometheus.AlreadyRegisteredError); !already {
			return err
		}
	} else {
		dbCollectors = append(dbCollectors, collector)
	}

	reg, err := otelsql.RegisterDBStatsMetrics(
		db,
		otelsql.WithAttributes(
			semconv.DBSystemMySQL,
			attribute.String("db.name", dbName),
		),
	)
	if err != nil {
		slog.Warn("failed to register otelsql DB stats metrics", slog.String("db_name", dbName), slog.String("error", err.Error()))
		return nil
	}
	dbStatsRegs = append(dbStatsRegs, reg)
	return nil
}

func unregisterDBStats() {
	metricsMu.Lock()
	defer metricsMu.Unlock()
	for _, reg := range dbStatsRegs {
		if reg != nil {
			_ = reg.Unregister()
		}
	}
	dbStatsRegs = nil
}

// outboxQueueDepthCollector reports live outbox depth by status ("pending", "dead_letter")
// on each Prometheus scrape using a bounded lightweight GROUP BY query.
type outboxQueueDepthCollector struct {
	db   *sql.DB
	desc *prometheus.Desc
}

func newOutboxQueueDepthCollector(db *sql.DB) *outboxQueueDepthCollector {
	return &outboxQueueDepthCollector{
		db: db,
		desc: prometheus.NewDesc(
			"ifritah_outbox_queue_depth",
			"Current number of outbox events by status.",
			[]string{"status"},
			nil,
		),
	}
}

func (c *outboxQueueDepthCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *outboxQueueDepthCollector) Collect(ch chan<- prometheus.Metric) {
	if c.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	rows, err := c.db.QueryContext(ctx,
		"SELECT status, COUNT(*) FROM outbox WHERE status IN ('pending', 'dead_letter') GROUP BY status",
	)
	if err != nil {
		slog.Warn("outbox queue depth scrape failed", slog.String("error", RedactString(err.Error())))
		return
	}
	defer rows.Close()

	counts := map[string]float64{
		"pending":     0,
		"dead_letter": 0,
	}
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			slog.Warn("outbox queue depth scan failed", slog.String("error", RedactString(err.Error())))
			return
		}
		if _, known := counts[status]; known {
			counts[status] = float64(count)
		}
	}
	if err := rows.Err(); err != nil {
		slog.Warn("outbox queue depth iteration failed", slog.String("error", RedactString(err.Error())))
		return
	}

	for _, status := range []string{"pending", "dead_letter"} {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, counts[status], status)
	}
}

// RegisterOutboxQueueCollector registers the ifritah_outbox_queue_depth Prometheus collector
// backed by db. Calling it again replaces the previously registered collector cleanly.
func RegisterOutboxQueueCollector(db *sql.DB) error {
	if db == nil {
		return nil
	}
	metricsMu.Lock()
	defer metricsMu.Unlock()
	initMetricsLocked()

	if outboxQueueCollector != nil {
		promRegistry.Unregister(outboxQueueCollector)
		outboxQueueCollector = nil
	}
	collector := newOutboxQueueDepthCollector(db)
	if err := promRegistry.Register(collector); err != nil {
		return err
	}
	outboxQueueCollector = collector
	return nil
}

// RecordHTTPRequest updates HTTP Prometheus counters and latency histograms.
func RecordHTTPRequest(method, route string, status int, duration time.Duration) {
	metricsMu.Lock()
	initMetricsLocked()
	reqCounter := httpRequests
	durHist := httpDuration
	metricsMu.Unlock()

	if route == "" {
		route = "unmatched"
	}
	sc := statusClass(status)
	reqCounter.WithLabelValues(method, route, sc).Inc()
	durHist.WithLabelValues(method, route, sc).Observe(duration.Seconds())
}

func statusClass(status int) string {
	switch {
	case status >= 100 && status < 200:
		return "1xx"
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	default:
		return "other"
	}
}

// IncHTTPInFlight increments the in-flight HTTP request gauge and returns a decrement func.
func IncHTTPInFlight() func() {
	metricsMu.Lock()
	initMetricsLocked()
	g := httpInFlight
	metricsMu.Unlock()
	g.Inc()
	return g.Dec
}

// RecordOutboxDrain records outbox drain counts and cycle duration.
func RecordOutboxDrain(published, failed, deadLettered int, duration time.Duration) {
	metricsMu.Lock()
	initMetricsLocked()
	pub := outboxPub
	fail := outboxFail
	dead := outboxDead
	dur := outboxDrain
	metricsMu.Unlock()

	if published > 0 {
		pub.Add(float64(published))
	}
	if failed > 0 {
		fail.Add(float64(failed))
	}
	if deadLettered > 0 {
		dead.Add(float64(deadLettered))
	}
	dur.Observe(duration.Seconds())
}

// MetricsHandlerFromEnv returns a protected Gin handler for GET /metrics reading
// METRICS_TOKEN from the environment on startup. If METRICS_TOKEN is empty, the
// endpoint fails closed (503) and never exposes metrics unauthenticated.
func MetricsHandlerFromEnv() gin.HandlerFunc {
	return MetricsHandler(os.Getenv("METRICS_TOKEN"))
}

// MetricsHandler returns a protected Prometheus exposition handler enforcing
// Authorization: Bearer <token> via subtle.ConstantTimeCompare.
// If token is empty, every request fails closed with 503 Service Unavailable.
func MetricsHandler(token string) gin.HandlerFunc {
	expected := []byte(strings.TrimSpace(token))
	promHandler := promhttp.HandlerFor(Registry(), promhttp.HandlerOpts{})

	return func(c *gin.Context) {
		if len(expected) == 0 {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"detail": "metrics endpoint is disabled",
			})
			return
		}

		provided, ok := extractMetricsBearerToken(c.GetHeader("Authorization"))
		if !ok || subtle.ConstantTimeCompare([]byte(provided), expected) != 1 {
			c.Header("WWW-Authenticate", `Bearer realm="metrics"`)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"detail": "unauthorized",
			})
			return
		}

		promHandler.ServeHTTP(c.Writer, c.Request)
	}
}

func extractMetricsBearerToken(authHeader string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return "", false
	}
	tok := strings.TrimSpace(authHeader[len(prefix):])
	if tok == "" {
		return "", false
	}
	return tok, true
}
