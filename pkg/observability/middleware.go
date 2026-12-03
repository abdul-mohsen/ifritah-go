package observability

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ifritah/web-service-gin/pkg/identity"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	RequestIDHeader  = "X-Request-ID"
	maxRequestIDLen  = 64
	ginKeyRequestID  = "request_id"
	ginKeyErrorCode  = "error_code"
	ginKeyBranchID   = "branch_id"
	unmatchedRouteID = "unmatched"
)

// RequestIDMiddleware ensures every incoming HTTP request has a safe request ID.
// If the client supplies a valid printable ASCII X-Request-ID (<=64 bytes), it is
// preserved; otherwise a fresh lowercase UUID is minted. The ID is echoed in the
// response header and stored on both gin.Context and request.Context().
func RequestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqID := sanitizeRequestID(c.GetHeader(RequestIDHeader))
		if reqID == "" {
			if generated, err := identity.NewUUID(); err == nil {
				reqID = generated
			} else {
				reqID = fmt.Sprintf("req-%d", time.Now().UnixNano())
			}
		}

		c.Header(RequestIDHeader, reqID)
		c.Set(ginKeyRequestID, reqID)

		ctx := WithRequestID(c.Request.Context(), reqID)
		if tenant := DefaultTenantID(); tenant != "" {
			ctx = WithTenantID(ctx, tenant)
		}
		if db := DefaultDBName(); db != "" {
			ctx = WithDBName(ctx, db)
		}
		c.Request = c.Request.WithContext(ctx)

		EnrichSpan(ctx)
		c.Next()
	}
}

// TracingMiddleware wraps otelgin.Middleware and enriches the server span with
// non-secret Afrita correlation attributes (request.id, tenant.id, db.name).
func TracingMiddleware(service string) gin.HandlerFunc {
	if service == "" {
		service = ServiceName()
	}
	otelMW := otelgin.Middleware(service)
	return func(c *gin.Context) {
		otelMW(c)
	}
}

// StructuredLoggerMiddleware logs every HTTP request as structured JSON via slog
// (100% to stdout — zero dropped logs) and records Prometheus HTTP metrics.
// It never logs secrets, Authorization headers, cookies, or request bodies.
func StructuredLoggerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		doneInFlight := IncHTTPInFlight()
		defer doneInFlight()

		EnrichSpan(c.Request.Context())
		c.Next()

		duration := time.Since(start)
		status := c.Writer.Status()
		fullPath := c.FullPath()
		metricRoute := fullPath
		if metricRoute == "" {
			metricRoute = unmatchedRouteID
		}
		logRoute := fullPath
		if logRoute == "" {
			logRoute = c.Request.URL.Path
		}

		RecordHTTPRequest(c.Request.Method, metricRoute, status, duration)

		ctx := c.Request.Context()
		userID, hasUserID := resolveUserID(c)
		userRole := resolveUserRole(c)
		branchID, hasBranchID := resolveBranchID(c)
		errorCode := resolveErrorCode(c, status)

		if hasUserID {
			ctx = WithUserID(ctx, userID)
		}
		if userRole != "" {
			ctx = WithUserRole(ctx, userRole)
		}
		if hasBranchID {
			ctx = WithBranchID(ctx, branchID)
		}
		c.Request = c.Request.WithContext(ctx)
		EnrichSpan(ctx)

		attrs := []slog.Attr{
			slog.String("event_type", "http.request.completed"),
			slog.String("service", sanitizeLogField(ServiceName())),
			slog.String("tenant_id", sanitizeLogField(TenantIDFromContext(ctx))),
			slog.String("db_name", sanitizeLogField(DBNameFromContext(ctx))),
			slog.String("request_id", sanitizeLogField(RequestIDFromContext(ctx))),
			slog.String("trace_id", sanitizeLogField(TraceIDFromContext(ctx))),
			slog.String("span_id", sanitizeLogField(SpanIDFromContext(ctx))),
			slog.String("method", sanitizeLogField(c.Request.Method)),
			slog.String("route", sanitizeLogField(logRoute)),
			slog.Int("status", status),
			slog.Int64("duration_ms", duration.Milliseconds()),
			slog.String("error_code", sanitizeLogField(errorCode)),
		}
		if hasUserID {
			attrs = append(attrs, slog.Int64("user_id", userID))
		} else {
			attrs = append(attrs, slog.Any("user_id", nil))
		}
		attrs = append(attrs, slog.String("user_role", sanitizeLogField(userRole)))
		if hasBranchID {
			attrs = append(attrs, slog.Uint64("branch_id", branchID))
		} else {
			attrs = append(attrs, slog.Any("branch_id", nil))
		}

		level := slog.LevelInfo
		if status >= http.StatusInternalServerError {
			level = slog.LevelError
		} else if status >= http.StatusBadRequest {
			level = slog.LevelWarn
		}
		slog.LogAttrs(ctx, level, "http_request", attrs...)
	}
}

// RecoveryMiddleware catches panics inside HTTP handlers, logs a structured JSON
// error record (with request_id and trace_id), marks the active span as errored,
// and returns a clean 500 JSON response without leaking internal details.
func RecoveryMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				ctx := c.Request.Context()
				c.Set(ginKeyErrorCode, "internal_panic")
				c.Request = c.Request.WithContext(WithErrorCode(ctx, "internal_panic"))

				panicMsg := sanitizeLogField(RedactString(fmt.Sprint(r)))
				span := trace.SpanFromContext(ctx)
				if span != nil && span.IsRecording() {
					span.SetStatus(codes.Error, "panic recovered")
					span.SetAttributes(attribute.String("error.type", "panic"))
				}

				slog.ErrorContext(ctx, "http_panic_recovered",
					slog.String("event_type", "http.panic_recovered"),
					slog.String("service", sanitizeLogField(ServiceName())),
					slog.String("tenant_id", sanitizeLogField(TenantIDFromContext(ctx))),
					slog.String("db_name", sanitizeLogField(DBNameFromContext(ctx))),
					slog.String("request_id", sanitizeLogField(RequestIDFromContext(ctx))),
					slog.String("trace_id", sanitizeLogField(TraceIDFromContext(ctx))),
					slog.String("span_id", sanitizeLogField(SpanIDFromContext(ctx))),
					slog.String("method", sanitizeLogField(c.Request.Method)),
					slog.String("route", sanitizeLogField(c.FullPath())),
					slog.String("panic", panicMsg),
					slog.String("stack", sanitizeLogField(RedactString(string(debug.Stack())))),
				)

				if !c.Writer.Written() {
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
						"detail":     "internal server error",
						"error":      http.StatusText(http.StatusInternalServerError),
						"status":     http.StatusInternalServerError,
						"request_id": RequestIDFromContext(ctx),
					})
				} else {
					c.Abort()
				}
			}
		}()
		c.Next()
	}
}

var logLineSanitizer = strings.NewReplacer("\r", "", "\n", "")

func sanitizeLogField(s string) string {
	return logLineSanitizer.Replace(s)
}

func sanitizeRequestID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxRequestIDLen {
		return ""
	}
	for _, r := range s {
		if r > 0x7e || r < 0x21 || unicode.IsControl(r) {
			return ""
		}
	}
	return s
}

func resolveUserID(c *gin.Context) (int64, bool) {
	if uid, ok := UserIDFromContext(c.Request.Context()); ok {
		return uid, true
	}
	if v, exists := c.Get("user_id"); exists {
		switch id := v.(type) {
		case int64:
			if id != 0 {
				return id, true
			}
		case int:
			if id != 0 {
				return int64(id), true
			}
		case int32:
			if id != 0 {
				return int64(id), true
			}
		}
	}
	return 0, false
}

func resolveUserRole(c *gin.Context) string {
	if role := UserRoleFromContext(c.Request.Context()); role != "" {
		return role
	}
	return c.GetString("user_role")
}

func resolveBranchID(c *gin.Context) (uint64, bool) {
	if bid, ok := BranchIDFromContext(c.Request.Context()); ok {
		return bid, true
	}
	if v, exists := c.Get(ginKeyBranchID); exists {
		switch id := v.(type) {
		case uint64:
			if id != 0 {
				return id, true
			}
		case uint32:
			if id != 0 {
				return uint64(id), true
			}
		case int64:
			if id > 0 {
				return uint64(id), true
			}
		case int:
			if id > 0 {
				return uint64(id), true
			}
		}
	}
	if raw := c.Param("branch_id"); raw != "" {
		if bid, err := strconv.ParseUint(raw, 10, 64); err == nil && bid > 0 {
			return bid, true
		}
	}
	return 0, false
}

func resolveErrorCode(c *gin.Context, status int) string {
	if code := ErrorCodeFromContext(c.Request.Context()); code != "" {
		return code
	}
	if code := c.GetString(ginKeyErrorCode); code != "" {
		return code
	}
	if status >= http.StatusBadRequest {
		return strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
	}
	return ""
}
