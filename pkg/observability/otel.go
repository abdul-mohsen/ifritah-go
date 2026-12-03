package observability

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace/noop"
)

const defaultServiceName = "ifritah-backend"

// Options controls InitWithOptions for tests and custom embedding.
type Options struct {
	LogWriter    io.Writer
	ServiceName  string
	TenantID     string
	DBName       string
	SpanExporter sdktrace.SpanExporter // optional test exporter override
}

// Init configures structured JSON logging (100% to stdout), W3C TraceContext +
// Baggage propagation, OpenTelemetry tracing (OTLP HTTP protobuf when configured,
// graceful no-op TracerProvider otherwise), and Prometheus metrics.
//
// It never fails fatally if the OTLP collector is unreachable: spans are exported
// asynchronously with a bounded queue and errors are logged safely.
func Init(ctx context.Context) (func(context.Context) error, error) {
	return InitWithOptions(ctx, Options{})
}

// InitWithOptions behaves like Init while allowing tests to inject writers or exporters.
func InitWithOptions(ctx context.Context, opts Options) (func(context.Context) error, error) {
	svc := opts.ServiceName
	if svc == "" {
		svc = strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	}
	if svc == "" {
		svc = defaultServiceName
	}
	db := opts.DBName
	if db == "" {
		db = strings.TrimSpace(os.Getenv("DBNAME"))
	}
	tenant := opts.TenantID
	if tenant == "" {
		tenant = strings.TrimSpace(os.Getenv("TENANT_KEY"))
	}
	SetServiceMetadata(svc, tenant, db)

	logWriter := opts.LogWriter
	if logWriter == nil {
		logWriter = os.Stdout
	}
	logger := slog.New(slog.NewJSONHandler(logWriter, &slog.HandlerOptions{
		Level: parseLogLevel(os.Getenv("LOG_LEVEL")),
	}))
	slog.SetDefault(logger)

	// Initialize Prometheus metrics registry eagerly.
	_ = Registry()

	// Always register W3C TraceContext + Baggage propagator even in no-op mode so
	// traceparent is extracted from HTTP requests, logged, stored in outbox, and forwarded to NATS.
	otel.SetTextMapPropagator(buildPropagator(os.Getenv("OTEL_PROPAGATORS")))

	// Surface OTel internal errors via structured slog without leaking secrets.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		if err == nil {
			return
		}
		slog.Warn("otel internal error",
			slog.String("service", ServiceName()),
			slog.String("error", RedactString(err.Error())),
		)
	}))

	var tp *sdktrace.TracerProvider
	if opts.SpanExporter != nil {
		var err error
		tp, err = newSDKTracerProvider(ctx, svc, tenant, db, opts.SpanExporter, true)
		if err != nil {
			return nil, err
		}
		otel.SetTracerProvider(tp)
	} else if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER")), "none") {
		otel.SetTracerProvider(noop.NewTracerProvider())
	} else if hasOTLPEndpoint() {
		protocol := strings.ToLower(strings.TrimSpace(firstNonEmpty(
			os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"),
			os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"),
			"http/protobuf",
		)))
		if protocol != "http/protobuf" {
			slog.Warn("unsupported OTLP traces protocol; falling back to no-op tracer provider",
				slog.String("service", svc),
				slog.String("protocol", protocol),
			)
			otel.SetTracerProvider(noop.NewTracerProvider())
		} else {
			exporter, err := otlptracehttp.New(ctx)
			if err != nil {
				slog.Warn("failed to initialize OTLP HTTP trace exporter; falling back to no-op tracer provider",
					slog.String("service", svc),
					slog.String("error", RedactString(err.Error())),
				)
				otel.SetTracerProvider(noop.NewTracerProvider())
			} else {
				tp, err = newSDKTracerProvider(ctx, svc, tenant, db, exporter, false)
				if err != nil {
					slog.Warn("failed to initialize OTel TracerProvider; falling back to no-op",
						slog.String("service", svc),
						slog.String("error", RedactString(err.Error())),
					)
					otel.SetTracerProvider(noop.NewTracerProvider())
				} else {
					otel.SetTracerProvider(tp)
				}
			}
		}
	} else {
		otel.SetTracerProvider(noop.NewTracerProvider())
	}

	shutdown := func(shutCtx context.Context) error {
		unregisterDBStats()
		if tp == nil {
			return nil
		}
		if shutCtx == nil {
			var cancel context.CancelFunc
			shutCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		return tp.Shutdown(shutCtx)
	}
	return shutdown, nil
}

func newSDKTracerProvider(ctx context.Context, svc, tenant, db string, exporter sdktrace.SpanExporter, syncExport bool) (*sdktrace.TracerProvider, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(svc),
	}
	if tenant != "" {
		attrs = append(attrs, attribute.String("tenant.id", tenant))
	}
	if db != "" {
		attrs = append(attrs, attribute.String("db.name", db))
	}

	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithProcessRuntimeDescription(),
		resource.WithHost(),
		resource.WithAttributes(attrs...),
	)
	if err != nil {
		res = resource.NewSchemaless(attrs...)
	}

	sampler := buildSampler(
		os.Getenv("OTEL_TRACES_SAMPLER"),
		os.Getenv("OTEL_TRACES_SAMPLER_ARG"),
	)

	var processor sdktrace.SpanProcessor
	if syncExport {
		processor = sdktrace.NewSimpleSpanProcessor(exporter)
	} else {
		// BatchSpanProcessor drops spans rather than blocking request goroutines if the collector is down.
		processor = sdktrace.NewBatchSpanProcessor(
			exporter,
			sdktrace.WithExportTimeout(5*time.Second),
			sdktrace.WithBatchTimeout(2*time.Second),
			sdktrace.WithMaxQueueSize(2048),
		)
	}

	return sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
		sdktrace.WithSpanProcessor(processor),
	), nil
}

func hasOTLPEndpoint() bool {
	return strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != "" ||
		strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != ""
}

func buildPropagator(spec string) propagation.TextMapPropagator {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		)
	}
	var props []propagation.TextMapPropagator
	for _, part := range strings.Split(trimmed, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "tracecontext":
			props = append(props, propagation.TraceContext{})
		case "baggage":
			props = append(props, propagation.Baggage{})
		case "none":
			return propagation.NewCompositeTextMapPropagator()
		}
	}
	if len(props) == 0 {
		return propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		)
	}
	return propagation.NewCompositeTextMapPropagator(props...)
}

func buildSampler(name, arg string) sdktrace.Sampler {
	ratio := 1.0
	if trimmed := strings.TrimSpace(arg); trimmed != "" {
		if parsed, err := strconv.ParseFloat(trimmed, 64); err == nil {
			ratio = parsed
		}
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(ratio)
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	case "parentbased_always_on", "":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	default:
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
