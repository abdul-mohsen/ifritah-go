package observability

import (
	"context"
	"log/slog"
	"strconv"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota + 1
	ctxKeyTenantID
	ctxKeyDBName
	ctxKeyUserID
	ctxKeyUsername
	ctxKeyUserRole
	ctxKeyBranchID
	ctxKeyStoreID
	ctxKeyErrorCode
)

var (
	runtimeMetaMu sync.RWMutex
	serviceName   = "ifritah-backend"
	tenantID      = ""
	dbName        = ""
)

// SetServiceMetadata updates the process-wide defaults attached to structured logs
// and spans when request context does not override them.
func SetServiceMetadata(service, tenant, db string) {
	runtimeMetaMu.Lock()
	defer runtimeMetaMu.Unlock()
	if service != "" {
		serviceName = service
	}
	if tenant != "" {
		tenantID = tenant
	}
	if db != "" {
		dbName = db
	}
}

// SetTenantID updates the process-wide tenant identifier (e.g. after LoadTenantKey).
func SetTenantID(tenant string) {
	runtimeMetaMu.Lock()
	defer runtimeMetaMu.Unlock()
	tenantID = tenant
}

// ServiceName returns the active OTEL_SERVICE_NAME (default "ifritah-backend").
func ServiceName() string {
	runtimeMetaMu.RLock()
	defer runtimeMetaMu.RUnlock()
	return serviceName
}

// DefaultTenantID returns the process-wide tenant identifier.
func DefaultTenantID() string {
	runtimeMetaMu.RLock()
	defer runtimeMetaMu.RUnlock()
	return tenantID
}

// DefaultDBName returns the process-wide tenant DB name.
func DefaultDBName() string {
	runtimeMetaMu.RLock()
	defer runtimeMetaMu.RUnlock()
	return dbName
}

func WithRequestID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyRequestID, id)
}

func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyRequestID).(string)
	return v
}

func WithTenantID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyTenantID, id)
}

func TenantIDFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(ctxKeyTenantID).(string); ok && v != "" {
			return v
		}
	}
	return DefaultTenantID()
}

func WithDBName(ctx context.Context, name string) context.Context {
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyDBName, name)
}

func DBNameFromContext(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(ctxKeyDBName).(string); ok && v != "" {
			return v
		}
	}
	return DefaultDBName()
}

func WithUserID(ctx context.Context, id int64) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyUserID, id)
}

func UserIDFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(ctxKeyUserID).(int64)
	return v, ok && v != 0
}

func WithUsername(ctx context.Context, username string) context.Context {
	if username == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyUsername, username)
}

func UsernameFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyUsername).(string)
	return v
}

func WithUserRole(ctx context.Context, role string) context.Context {
	if role == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyUserRole, role)
}

func UserRoleFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyUserRole).(string)
	return v
}

func WithBranchID(ctx context.Context, id uint64) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyBranchID, id)
}

func BranchIDFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(ctxKeyBranchID).(uint64)
	return v, ok && v != 0
}

func WithStoreID(ctx context.Context, id uint64) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyStoreID, id)
}

func StoreIDFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(ctxKeyStoreID).(uint64)
	return v, ok && v != 0
}

func WithErrorCode(ctx context.Context, code string) context.Context {
	if code == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyErrorCode, code)
}

func ErrorCodeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyErrorCode).(string)
	return v
}

// WithActor attaches authenticated user identity to ctx and enriches any active span.
func WithActor(ctx context.Context, userID int64, username, role string) context.Context {
	ctx = WithUserID(ctx, userID)
	ctx = WithUsername(ctx, username)
	ctx = WithUserRole(ctx, role)
	EnrichSpan(ctx)
	return ctx
}

// TraceIDFromContext returns the 32-char lowercase W3C trace ID from ctx, or "".
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID().String()
}

// SpanIDFromContext returns the 16-char lowercase W3C span ID from ctx, or "".
func SpanIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	return sc.SpanID().String()
}

// TraceparentFromContext serializes the active trace context into W3C traceparent format,
// returning "" when no valid span context is present.
func TraceparentFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if tp := carrier.Get("traceparent"); tp != "" {
		return tp
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	p := propagation.TraceContext{}
	p.Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

// ContextWithTraceparent extracts a W3C traceparent string into ctx using the global propagator.
func ContextWithTraceparent(ctx context.Context, traceparent string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if traceparent == "" {
		return ctx
	}
	carrier := propagation.MapCarrier{"traceparent": traceparent}
	extracted := otel.GetTextMapPropagator().Extract(ctx, carrier)
	if trace.SpanContextFromContext(extracted).IsValid() {
		return extracted
	}
	return (propagation.TraceContext{}).Extract(ctx, carrier)
}

// EnrichSpan attaches safe correlation attributes from ctx onto the active span.
// It never attaches secrets or PII payloads.
func EnrichSpan(ctx context.Context, extra ...attribute.KeyValue) {
	if ctx == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if span == nil || !span.IsRecording() {
		return
	}
	attrs := make([]attribute.KeyValue, 0, 6+len(extra))
	if reqID := RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, attribute.String("request.id", reqID))
	}
	if tenant := TenantIDFromContext(ctx); tenant != "" {
		attrs = append(attrs, attribute.String("tenant.id", tenant))
	}
	if db := DBNameFromContext(ctx); db != "" {
		attrs = append(attrs, attribute.String("db.name", db))
	}
	if uid, ok := UserIDFromContext(ctx); ok {
		attrs = append(attrs, attribute.String("enduser.id", strconv.FormatInt(uid, 10)))
	}
	if role := UserRoleFromContext(ctx); role != "" {
		attrs = append(attrs, attribute.String("user.role", role))
	}
	if bid, ok := BranchIDFromContext(ctx); ok {
		attrs = append(attrs, attribute.Int64("branch.id", int64(bid)))
	}
	for _, kv := range extra {
		if IsSensitiveKey(string(kv.Key)) {
			continue
		}
		attrs = append(attrs, kv)
	}
	if len(attrs) > 0 {
		span.SetAttributes(attrs...)
	}
}

// LoggerFromContext returns a structured slog.Logger enriched with service, tenant,
// request, trace, and actor fields from ctx.
func LoggerFromContext(ctx context.Context) *slog.Logger {
	args := []any{
		slog.String("service", ServiceName()),
		slog.String("tenant_id", TenantIDFromContext(ctx)),
		slog.String("db_name", DBNameFromContext(ctx)),
		slog.String("request_id", RequestIDFromContext(ctx)),
		slog.String("trace_id", TraceIDFromContext(ctx)),
		slog.String("span_id", SpanIDFromContext(ctx)),
	}
	if uid, ok := UserIDFromContext(ctx); ok {
		args = append(args, slog.Int64("user_id", uid))
	}
	if role := UserRoleFromContext(ctx); role != "" {
		args = append(args, slog.String("user_role", role))
	}
	if bid, ok := BranchIDFromContext(ctx); ok {
		args = append(args, slog.Uint64("branch_id", bid))
	}
	return slog.Default().With(args...)
}
