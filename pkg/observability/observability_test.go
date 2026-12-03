package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestInitNoOpPreservesTraceparentAndLogsStructuredJSON(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_PROPAGATORS", "")

	var logBuf bytes.Buffer
	shutdown, err := InitWithOptions(context.Background(), Options{
		LogWriter:   &logBuf,
		ServiceName: "ifritah-backend-test",
		TenantID:    "acme-tenant",
		DBName:      "tenant_acme",
	})
	if err != nil {
		t.Fatalf("InitWithOptions: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	const (
		wantTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
		wantSpanID      = "00f067aa0ba902b7"
		wantTraceparent = "00-" + wantTraceID + "-" + wantSpanID + "-01"
		wantReqID       = "req-trace-check-001"
	)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(
		RequestIDMiddleware(),
		TracingMiddleware(ServiceName()),
		StructuredLoggerMiddleware(),
		RecoveryMiddleware(),
	)

	var handlerTraceparent string
	var handlerTraceID string
	var handlerReqID string
	r.GET("/api/v2/branches/:branch_id/ping", func(c *gin.Context) {
		ctx := WithActor(c.Request.Context(), 42, "cashier", "manager")
		ctx = WithBranchID(ctx, 7)
		c.Request = c.Request.WithContext(ctx)
		handlerTraceparent = TraceparentFromContext(ctx)
		handlerTraceID = TraceIDFromContext(ctx)
		handlerReqID = RequestIDFromContext(ctx)
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v2/branches/7/ping", nil)
	req.Header.Set("traceparent", wantTraceparent)
	req.Header.Set("tracestate", "vendor=abc")
	req.Header.Set("baggage", "tenant=acme-tenant")
	req.Header.Set(RequestIDHeader, wantReqID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", w.Code)
	}
	if got := w.Header().Get(RequestIDHeader); got != wantReqID {
		t.Fatalf("response X-Request-ID = %q; want %q", got, wantReqID)
	}
	if handlerTraceID != wantTraceID {
		t.Fatalf("handler trace_id = %q; want %q", handlerTraceID, wantTraceID)
	}
	if handlerTraceparent != wantTraceparent {
		t.Fatalf("handler traceparent = %q; want %q", handlerTraceparent, wantTraceparent)
	}
	if handlerReqID != wantReqID {
		t.Fatalf("handler request_id = %q; want %q", handlerReqID, wantReqID)
	}

	// Verify structured JSON log record has all required contract fields.
	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("expected structured JSON log line on stdout buffer, got empty")
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &entry); err != nil {
		t.Fatalf("log line is not valid JSON: %v (line=%q)", err, lines[len(lines)-1])
	}
	for _, field := range []string{
		"event_type", "service", "tenant_id", "db_name", "request_id", "trace_id", "span_id",
		"user_id", "user_role", "branch_id", "method", "route", "status", "duration_ms", "error_code",
	} {
		if _, exists := entry[field]; !exists {
			t.Errorf("log entry missing required field %q: %v", field, entry)
		}
	}
	if entry["event_type"] != "http.request.completed" {
		t.Errorf("event_type = %v; want http.request.completed", entry["event_type"])
	}
	// Verify duration_ms is emitted as an integer (matching Alloy ^[0-9]{1,9}$), not float.
	rawLine := lines[len(lines)-1]
	if !strings.Contains(rawLine, `"duration_ms":`) || strings.Contains(rawLine, `"duration_ms":0.`) {
		t.Errorf("duration_ms must be integer milliseconds in JSON log: %s", rawLine)
	}
	if dur, ok := entry["duration_ms"].(float64); !ok || dur != float64(int64(dur)) {
		t.Errorf("duration_ms = %v; want non-fractional integer", entry["duration_ms"])
	}
	if entry["service"] != "ifritah-backend-test" || entry["tenant_id"] != "acme-tenant" || entry["db_name"] != "tenant_acme" {
		t.Errorf("unexpected service/tenant/db fields: %v", entry)
	}
	if entry["trace_id"] != wantTraceID || entry["span_id"] != wantSpanID || entry["request_id"] != wantReqID {
		t.Errorf("unexpected trace/request correlation fields: %v", entry)
	}
	if entry["user_id"] != float64(42) || entry["user_role"] != "manager" || entry["branch_id"] != float64(7) {
		t.Errorf("unexpected actor/branch fields: %v", entry)
	}
	if entry["method"] != "GET" || entry["route"] != "/api/v2/branches/:branch_id/ping" || entry["status"] != float64(200) {
		t.Errorf("unexpected HTTP fields: %v", entry)
	}
}

func TestRequestIDMiddlewareMintsUUIDWhenMissingOrMalformed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestIDMiddleware())
	r.GET("/ping", func(c *gin.Context) {
		c.String(http.StatusOK, RequestIDFromContext(c.Request.Context()))
	})

	for name, headerVal := range map[string]string{
		"missing":       "",
		"control chars": "bad\r\nid",
		"spaces":        "bad id",
		"too long":      strings.Repeat("a", 65),
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/ping", nil)
			if headerVal != "" {
				req.Header.Set(RequestIDHeader, headerVal)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			got := w.Header().Get(RequestIDHeader)
			if len(got) != 36 || got == headerVal {
				t.Fatalf("minted X-Request-ID = %q; want 36-char UUID", got)
			}
			if w.Body.String() != got {
				t.Fatalf("context request_id %q != header %q", w.Body.String(), got)
			}
		})
	}
}

func TestRecoveryMiddlewareLogsRedactedPanicAndReturns500(t *testing.T) {
	var logBuf bytes.Buffer
	shutdown, err := InitWithOptions(context.Background(), Options{
		LogWriter:   &logBuf,
		ServiceName: "ifritah-backend-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(
		RequestIDMiddleware(),
		TracingMiddleware(ServiceName()),
		StructuredLoggerMiddleware(),
		RecoveryMiddleware(),
	)
	r.GET("/boom", func(c *gin.Context) {
		panic("auth failed for Bearer eyJhbGciOiJIUzUxMiJ9.topsecret.sig")
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500", w.Code)
	}
	logged := logBuf.String()
	if strings.Contains(logged, "topsecret") {
		t.Fatalf("panic log leaked Bearer token: %s", logged)
	}
	if !strings.Contains(logged, "internal_panic") {
		t.Fatalf("expected error_code internal_panic in logs: %s", logged)
	}
	if !strings.Contains(logged, `"event_type":"http.panic_recovered"`) {
		t.Fatalf("expected event_type http.panic_recovered in logs: %s", logged)
	}
}

func TestInitHonorsOtelTracesExporterNone(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_TRACES_EXPORTER", "none")

	shutdown, err := InitWithOptions(context.Background(), Options{
		LogWriter:   &bytes.Buffer{},
		ServiceName: "ifritah-noop-override",
	})
	if err != nil {
		t.Fatalf("InitWithOptions: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	_, span := otel.Tracer("test").Start(context.Background(), "op")
	defer span.End()
	if span.IsRecording() {
		t.Fatalf("expected non-recording no-op span when OTEL_TRACES_EXPORTER=none")
	}
}

func TestSDKTracerSpanEnrichmentDropsSensitiveAttributes(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	var logBuf bytes.Buffer
	shutdown, err := InitWithOptions(context.Background(), Options{
		LogWriter:    &logBuf,
		ServiceName:  "ifritah-backend-span-test",
		TenantID:     "tenant-a",
		DBName:       "tenant_a",
		SpanExporter: exporter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := otel.Tracer("test").Start(context.Background(), "test-op")
	ctx = WithRequestID(ctx, "req-99")
	ctx = WithActor(ctx, 11, "admin", "admin")
	ctx = WithBranchID(ctx, 3)
	EnrichSpan(ctx,
		attribute.String("otp", "123456"),
		attribute.String("password", "secret-pass"),
		attribute.String("entity.type", "bill"),
	)
	span.End()

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported spans = %d; want 1", len(spans))
	}
	attrs := map[string]any{}
	for _, kv := range spans[0].Attributes {
		attrs[string(kv.Key)] = kv.Value.AsInterface()
	}
	if _, leaked := attrs["otp"]; leaked {
		t.Fatalf("sensitive attribute otp was attached to span")
	}
	if _, leaked := attrs["password"]; leaked {
		t.Fatalf("sensitive attribute password was attached to span")
	}
	if attrs["request.id"] != "req-99" || attrs["tenant.id"] != "tenant-a" || attrs["entity.type"] != "bill" {
		t.Fatalf("missing expected span attributes: %v", attrs)
	}
	if attrs["enduser.id"] != "11" {
		t.Fatalf("enduser.id = %#v (%T); want string \"11\"", attrs["enduser.id"], attrs["enduser.id"])
	}
	if attrs["user.role"] != "admin" {
		t.Fatalf("user.role = %#v; want \"admin\"", attrs["user.role"])
	}
	if attrs["branch.id"] != int64(3) {
		t.Fatalf("branch.id = %#v; want 3", attrs["branch.id"])
	}
}

func TestStructuredLoggerFoldsGinContextIntoSpanAttributes(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	shutdown, err := InitWithOptions(context.Background(), Options{
		LogWriter:    &bytes.Buffer{},
		ServiceName:  "ifritah-span-fold-test",
		TenantID:     "acme",
		SpanExporter: exporter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(
		RequestIDMiddleware(),
		TracingMiddleware(ServiceName()),
		StructuredLoggerMiddleware(),
	)
	r.GET("/api/v2/branches/:branch_id/check", func(c *gin.Context) {
		c.Set("user_id", int64(51))
		c.Set("user_role", "manager")
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v2/branches/9/check", nil)
	r.ServeHTTP(w, req)

	spans := exporter.GetSpans()
	if len(spans) == 0 {
		t.Fatal("expected at least 1 exported span")
	}
	attrs := map[string]any{}
	for _, kv := range spans[0].Attributes {
		attrs[string(kv.Key)] = kv.Value.AsInterface()
	}
	if attrs["enduser.id"] != "51" || attrs["user.role"] != "manager" || attrs["branch.id"] != int64(9) {
		t.Fatalf("expected Gin context attributes folded onto span; got %v", attrs)
	}
}

func TestNATSHeaderCarrierPreservesExactLowercaseKeys(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	shutdown, err := InitWithOptions(context.Background(), Options{
		LogWriter:    &bytes.Buffer{},
		ServiceName:  "ifritah-nats-test",
		TenantID:     "acme",
		SpanExporter: exporter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	// Build a context with active span, tracestate, baggage, request_id, user_id, and tenant_id.
	ts, err := trace.ParseTraceState("vendor=val1")
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
		TraceState: ts,
		Remote:     true,
	})
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), sc)
	m, err := baggage.NewMember("tenant", "acme")
	if err != nil {
		t.Fatal(err)
	}
	bag, err := baggage.New(m)
	if err != nil {
		t.Fatal(err)
	}
	ctx = baggage.ContextWithBaggage(ctx, bag)
	ctx = WithRequestID(ctx, "req-nats-1")
	ctx = WithUserID(ctx, 88)

	hdr := nats.Header{}
	InjectNATSHeaders(ctx, hdr, "acme")

	// Assert exact map keys (NOT via hdr.Get which canonicalizes via MIMEHeader!).
	rawMap := map[string][]string(hdr)
	expectedKeys := []string{"traceparent", "tracestate", "baggage", "x-request-id", "x-enduser-id", "x-tenant-id"}
	for _, k := range expectedKeys {
		if vals, ok := rawMap[k]; !ok || len(vals) == 0 || vals[0] == "" {
			t.Errorf("raw nats.Header missing exact lowercase key %q; map=%v", k, rawMap)
		}
	}
	for _, forbidden := range []string{"Traceparent", "Tracestate", "Baggage", "X-Request-Id", "X-Enduser-Id", "X-Tenant-Id"} {
		if _, canonicalized := rawMap[forbidden]; canonicalized {
			t.Errorf("nats.Header key was canonicalized to %q; must preserve lowercase", forbidden)
		}
	}

	// Verify exact values and round-trip extraction.
	carrier := NATSHeaderCarrier(hdr)
	if got := carrier.Get("traceparent"); got != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
		t.Fatalf("traceparent = %q", got)
	}
	if got := carrier.Get("tracestate"); got != "vendor=val1" {
		t.Fatalf("tracestate = %q", got)
	}
	if got := carrier.Get("x-request-id"); got != "req-nats-1" {
		t.Fatalf("x-request-id = %q", got)
	}
	if got := carrier.Get("x-enduser-id"); got != "88" {
		t.Fatalf("x-enduser-id = %q", got)
	}
	if got := carrier.Get("x-tenant-id"); got != "acme" {
		t.Fatalf("x-tenant-id = %q", got)
	}
	if len(carrier.Keys()) != len(expectedKeys) {
		t.Fatalf("Keys() = %v; want %d keys", carrier.Keys(), len(expectedKeys))
	}

	extracted := ExtractNATSHeaders(context.Background(), hdr)
	if TraceIDFromContext(extracted) != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("extracted trace_id = %q", TraceIDFromContext(extracted))
	}
	if RequestIDFromContext(extracted) != "req-nats-1" {
		t.Fatalf("extracted request_id = %q", RequestIDFromContext(extracted))
	}
	if uid, ok := UserIDFromContext(extracted); !ok || uid != 88 {
		t.Fatalf("extracted user_id = %d, %t; want 88, true", uid, ok)
	}
	if TenantIDFromContext(extracted) != "acme" {
		t.Fatalf("extracted tenant_id = %q", TenantIDFromContext(extracted))
	}
}

func TestMetricsHandlerEnforcesConstantTimeBearerAuthAndFailsClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Register a sqlmock DB so DB stats and outbox queue depth collectors appear on /metrics.
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if err := RegisterDBStats(sqlDB, "metrics_test_db"); err != nil {
		t.Fatalf("RegisterDBStats: %v", err)
	}
	if err := RegisterOutboxQueueCollector(sqlDB); err != nil {
		t.Fatalf("RegisterOutboxQueueCollector: %v", err)
	}
	RecordHTTPRequest("GET", "/healthz", 200, 0)
	RecordOutboxDrain(2, 1, 0, 0)

	t.Run("fails closed when METRICS_TOKEN is empty", func(t *testing.T) {
		r := gin.New()
		r.GET("/metrics", MetricsHandler(""))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d; want 503 when token empty", w.Code)
		}
	})

	const token = "super-secret-metrics-token-123"
	r := gin.New()
	r.GET("/metrics", MetricsHandler(token))

	for name, authHeader := range map[string]string{
		"missing header":   "",
		"wrong scheme":     "Basic dXNlcjpwYXNz",
		"prefix substring": "X-Bearer " + token,
		"empty bearer":     "Bearer ",
		"wrong token":      "Bearer wrong-token",
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			r.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d; want 401 (body=%q)", w.Code, w.Body.String())
			}
		})
	}

	t.Run("valid bearer token serves Prometheus exposition", func(t *testing.T) {
		mock.ExpectQuery(`SELECT status, COUNT\(\*\) FROM outbox`).
			WillReturnRows(sqlmock.NewRows([]string{"status", "count"}).
				AddRow("pending", int64(4)).
				AddRow("dead_letter", int64(2)))

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%q)", w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, metricName := range []string{
			"go_goroutines",
			`ifritah_http_requests_total{method="GET",route="/healthz",status_class="2xx"}`,
			"ifritah_http_request_duration_seconds",
			"ifritah_outbox_events_published_total",
			`ifritah_outbox_queue_depth{status="pending"} 4`,
			`ifritah_outbox_queue_depth{status="dead_letter"} 2`,
			"go_sql_open_connections",
		} {
			if !strings.Contains(body, metricName) {
				t.Errorf("/metrics output missing %q", metricName)
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("outbox queue depth query not executed: %v", err)
		}
	})
}

func TestStripSensitiveRecursivelyRemovesSecrets(t *testing.T) {
	input := map[string]any{
		"username":                  "alice",
		"role":                      "admin",
		"password":                  "plain-pass",
		"passwd":                    "plain-passwd",
		"JWT_SECERT_KEY":            "jwt-key",
		"NATS_PASSWORD":             "nats-pass",
		"METRICS_TOKEN":             "metrics-tok",
		"otp":                       "123456",
		"zatca_private_key":         "-----BEGIN EC PRIVATE KEY-----\nSECRET\n-----END EC PRIVATE KEY-----",
		"zatca_compliance_secret":   "comp-sec",
		"zatca_production_password": "prod-pass",
		"Authorization":             "Bearer eyJ.abc.def",
		"cookie":                    "sid=xyz",
		"refresh_token":             "ref-123",
		"nested": map[string]any{
			"city":        "Riyadh",
			"private_key": "pem",
			"token":       "tok",
			"note":        "use Bearer secretvalue123 here",
		},
		"items": []any{
			map[string]any{"name": "part", "secret": "hidden"},
		},
	}

	clean, ok := StripSensitive(input).(map[string]any)
	if !ok {
		t.Fatalf("StripSensitive returned %T", clean)
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	for _, leaked := range []string{
		"plain-pass", "plain-passwd", "jwt-key", "nats-pass", "metrics-tok",
		"123456", "BEGIN EC PRIVATE KEY", "comp-sec", "prod-pass", "eyJ.abc.def",
		"sid=xyz", "ref-123", "secretvalue123", "hidden",
	} {
		if strings.Contains(text, leaked) {
			t.Errorf("sanitized JSON leaked secret %q: %s", leaked, text)
		}
	}
	if clean["username"] != "alice" || clean["role"] != "admin" {
		t.Errorf("benign fields were modified: %v", clean)
	}
	nested := clean["nested"].(map[string]any)
	if nested["city"] != "Riyadh" {
		t.Errorf("nested benign field lost: %v", nested)
	}
	if !strings.Contains(nested["note"].(string), RedactedPlaceholder) {
		t.Errorf("embedded Bearer token was not redacted: %v", nested["note"])
	}
}

func TestBuildSamplerAndPropagatorEnvParsing(t *testing.T) {
	samplers := []struct {
		name string
		arg  string
		want string
	}{
		{"always_on", "", sdktrace.AlwaysSample().Description()},
		{"always_off", "", sdktrace.NeverSample().Description()},
		{"traceidratio", "0.25", sdktrace.TraceIDRatioBased(0.25).Description()},
		{"parentbased_always_on", "", sdktrace.ParentBased(sdktrace.AlwaysSample()).Description()},
		{"parentbased_always_off", "", sdktrace.ParentBased(sdktrace.NeverSample()).Description()},
		{"parentbased_traceidratio", "0.5", sdktrace.ParentBased(sdktrace.TraceIDRatioBased(0.5)).Description()},
	}
	for _, tc := range samplers {
		if got := buildSampler(tc.name, tc.arg).Description(); got != tc.want {
			t.Errorf("buildSampler(%q, %q) = %q; want %q", tc.name, tc.arg, got, tc.want)
		}
	}

	if fields := buildPropagator("none").Fields(); len(fields) != 0 {
		t.Fatalf("none propagator fields = %v; want empty", fields)
	}
	if fields := buildPropagator("").Fields(); len(fields) < 3 {
		t.Fatalf("default propagator fields = %v; want traceparent, tracestate, baggage", fields)
	}
}
