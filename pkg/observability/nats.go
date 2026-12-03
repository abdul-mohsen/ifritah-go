package observability

import (
	"context"
	"strconv"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// Compile-time check that NATSHeaderCarrier implements OTel's TextMapCarrier.
var _ propagation.TextMapCarrier = (NATSHeaderCarrier)(nil)

// NATSHeaderCarrier adapts nats.Header as an OpenTelemetry TextMapCarrier WITHOUT
// canonicalizing header key case.
//
// CRITICAL: nats.Header.Set/Get internally delegates to textproto.MIMEHeader, which
// canonicalizes "traceparent" to "Traceparent". NATS headers are case-sensitive on
// the wire and across subscribers, so this carrier accesses the underlying map directly
// to preserve exact lowercase keys ("traceparent", "tracestate", "baggage",
// "x-request-id", "x-enduser-id", "x-tenant-id").
type NATSHeaderCarrier nats.Header

// Get returns the first value associated with the exact case-sensitive key.
func (c NATSHeaderCarrier) Get(key string) string {
	if c == nil {
		return ""
	}
	vals := c[key]
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// Set writes value under the exact case-sensitive key without canonicalization.
func (c NATSHeaderCarrier) Set(key, value string) {
	if c == nil {
		return
	}
	c[key] = []string{value}
}

// Keys returns all exact keys stored in the NATS header map.
func (c NATSHeaderCarrier) Keys() []string {
	if c == nil {
		return nil
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

// InjectNATSHeaders writes W3C trace context (traceparent, tracestate, baggage) and
// Afrita cross-service correlation headers (x-request-id, x-enduser-id, x-tenant-id)
// into hdr using strict lowercase key preservation.
func InjectNATSHeaders(ctx context.Context, hdr nats.Header, tenantOverride string) {
	if hdr == nil {
		return
	}
	carrier := NATSHeaderCarrier(hdr)
	if ctx != nil {
		otel.GetTextMapPropagator().Inject(ctx, carrier)
		if reqID := RequestIDFromContext(ctx); reqID != "" {
			carrier.Set("x-request-id", reqID)
		}
		if uid, ok := UserIDFromContext(ctx); ok {
			carrier.Set("x-enduser-id", strconv.FormatInt(uid, 10))
		}
	}
	tenant := tenantOverride
	if tenant == "" && ctx != nil {
		tenant = TenantIDFromContext(ctx)
	}
	if tenant != "" {
		carrier.Set("x-tenant-id", tenant)
	}
}

// ExtractNATSHeaders reads W3C trace context and correlation headers from hdr into ctx.
func ExtractNATSHeaders(ctx context.Context, hdr nats.Header) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if hdr == nil {
		return ctx
	}
	carrier := NATSHeaderCarrier(hdr)
	ctx = otel.GetTextMapPropagator().Extract(ctx, carrier)
	if reqID := carrier.Get("x-request-id"); reqID != "" {
		ctx = WithRequestID(ctx, reqID)
	}
	if tenant := carrier.Get("x-tenant-id"); tenant != "" {
		ctx = WithTenantID(ctx, tenant)
	}
	if rawUID := carrier.Get("x-enduser-id"); rawUID != "" {
		if uid, err := strconv.ParseInt(rawUID, 10, 64); err == nil && uid != 0 {
			ctx = WithUserID(ctx, uid)
		}
	}
	return ctx
}
