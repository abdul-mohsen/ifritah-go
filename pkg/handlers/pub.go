package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ifritah/web-service-gin/pkg/identity"
	"ifritah/web-service-gin/pkg/observability"
	"ifritah/web-service-gin/pkg/outbox"
)

// The outbox drainer publishes through ZatcaPublisher.
var (
	_ outbox.Publisher    = (*ZatcaPublisher)(nil)
	_ outbox.MsgPublisher = (*ZatcaPublisher)(nil)
)

// onboardTimeout bounds the wait for the daemon's answer to an onboarding request. The daemon answers at once, and the
// onboarding itself runs after the answer.
const onboardTimeout = 10 * time.Second

// Message is the envelope the ZATCA daemon reads for one final sale. The backend sets every field. The daemon never generates
// tenant, request, event, EGS, or invoice identity.
type Message struct {
	DocType            string `json:"doc_type"`
	ID                 int64  `json:"id"`
	BranchID           int64  `json:"branch_id"`
	DBName             string `json:"db_name"`
	TenantKey          string `json:"tenant_key"`
	PosID              string `json:"pos_id"`
	BillRequestID      string `json:"bill_request_id"`
	EventID            string `json:"event_id"`
	EGSSequenceID      string `json:"egs_sequence_id"`
	InvoiceUUID        string `json:"invoice_uuid"`
	RequestFingerprint string `json:"request_fingerprint"`
}

// OnboardRequest asks the daemon to onboard a branch with the OTP from the Fatoora portal. It is a request and not an outbox
// event, because the OTP is a one-time secret: it is never written to MySQL, and the daemon keeps it in memory only (D18).
type OnboardRequest struct {
	DBName    string `json:"db_name"`
	TenantKey string `json:"tenant_key"`
	BranchID  int64  `json:"branch_id"`
	OTP       string `json:"otp"`
}

// OnboardReply is the daemon's answer to an OnboardRequest. It never repeats the OTP.
type OnboardReply struct {
	Accepted bool   `json:"accepted"`
	Error    string `json:"error,omitempty"`
}

// OnboardRejectedError means the daemon refused an onboarding request, with the reason it gave.
type OnboardRejectedError struct {
	Reason string
}

func (e *OnboardRejectedError) Error() string {
	return "onboarding refused: " + e.Reason
}

type ZatcaPublisher struct {
	js        nats.JetStreamContext
	nc        *nats.Conn
	dbName    string
	tenantKey string
	once      sync.Once
}

// NewZATCAPublisher connects to NATS for the tenant. DBNAME names the tenant database in every subject, and
// tenantKey is company.tenant_key, as LoadTenantKey reads it. A NATS server that is down at startup does not
// stop the backend. The connection keeps retrying, and the outbox keeps the events until they are published.
func NewZATCAPublisher(tenantKey string) (*ZatcaPublisher, error) {
	return newZATCAPublisher(
		env("NATS_URL", "nats://localhost:4222"),
		env("DBNAME", ""),
		tenantKey,
		os.Getenv("NATS_USER"),
		os.Getenv("NATS_PASSWORD"),
	)
}

func newZATCAPublisher(natsURL, dbName, tenantKey, user, password string, extraOpts ...nats.Option) (*ZatcaPublisher, error) {
	if dbName == "" {
		return nil, fmt.Errorf("DBNAME env var is required")
	}

	authOptions, err := natsAuthOptions(user, password)
	if err != nil {
		return nil, err
	}
	options := append(authOptions,
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(10*time.Second),
		// Disable client-side reconnect buffering: outbox events retry durably from MySQL,
		// and one-time OTP onboarding requests must never be buffered for replay after reconnect.
		nats.ReconnectBufSize(-1),
		nats.Timeout(5*time.Second),
		nats.IgnoreAuthErrorAbort(),
		nats.ErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, err error) {
			if sub != nil {
				log.Printf("[zatca-publisher] nats async error on %s: %v", sub.Subject, err)
				return
			}
			log.Printf("[zatca-publisher] nats async error: %v", err)
		}),
		nats.ConnectHandler(func(nc *nats.Conn) {
			log.Printf("[zatca-publisher] NATS connected to %s", nc.ConnectedUrlRedacted())
		}),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				log.Printf("[zatca-publisher] nats disconnected: %v", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			log.Printf("[zatca-publisher] NATS reconnected to %s", nc.ConnectedUrlRedacted())
		}),
		nats.ClosedHandler(func(_ *nats.Conn) {
			log.Printf("[zatca-publisher] NATS connection closed")
		}),
	)
	options = append(options, extraOpts...)
	nc, err := nats.Connect(natsURL, options...)
	if err != nil {
		return nil, fmt.Errorf("nats connect: %w", err)
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("jetstream: %w", err)
	}

	return &ZatcaPublisher{js: js, nc: nc, dbName: dbName, tenantKey: tenantKey}, nil
}

func natsAuthOptions(user, password string) ([]nats.Option, error) {
	if user == "" && password == "" {
		return nil, nil
	}
	if user == "" || password == "" {
		return nil, fmt.Errorf("NATS_USER and NATS_PASSWORD must be configured together")
	}
	return []nats.Option{nats.UserInfo(user, password)}, nil
}

func (p *ZatcaPublisher) Close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.nc != nil {
			p.nc.Close()
		}
	})
}

func (p *ZatcaPublisher) ensureConnected() error {
	if p == nil || p.nc == nil {
		return nats.ErrInvalidConnection
	}
	switch p.nc.Status() {
	case nats.CONNECTED:
		return nil
	case nats.CLOSED:
		return wrapNATSAuthContext(nats.ErrConnectionClosed, p.nc.LastError())
	case nats.RECONNECTING, nats.CONNECTING:
		return wrapNATSAuthContext(nats.ErrConnectionReconnecting, p.nc.LastError())
	case nats.DRAINING_SUBS, nats.DRAINING_PUBS:
		return nats.ErrConnectionDraining
	default:
		return wrapNATSAuthContext(nats.ErrDisconnected, p.nc.LastError())
	}
}

func wrapNATSAuthContext(stateErr, lastErr error) error {
	if isNATSAuthError(lastErr) {
		return fmt.Errorf("%w: %w", stateErr, lastErr)
	}
	return stateErr
}

func isNATSAuthError(err error) bool {
	return errors.Is(err, nats.ErrAuthorization) ||
		errors.Is(err, nats.ErrAuthExpired) ||
		errors.Is(err, nats.ErrAuthRevoked) ||
		errors.Is(err, nats.ErrPermissionViolation)
}

func isNATSUnavailableError(err error) bool {
	return errors.Is(err, nats.ErrDisconnected) ||
		errors.Is(err, nats.ErrConnectionReconnecting) ||
		errors.Is(err, nats.ErrConnectionClosed) ||
		errors.Is(err, nats.ErrConnectionDraining) ||
		errors.Is(err, nats.ErrNoServers) ||
		errors.Is(err, nats.ErrReconnectBufExceeded) ||
		errors.Is(err, nats.ErrInvalidConnection)
}

// BillEvent returns the outbox event that asks ZATCA to submit a final sale. The sale writes the event in its
// own transaction, and the drainer publishes it after the commit. The event ID is created here, once, and
// every retry publishes with the same ID.
func (p *ZatcaPublisher) BillEvent(billID uint64, branchID uint32, ident billIdentity) (outbox.Event, error) {
	if billID > math.MaxInt64 {
		return outbox.Event{}, fmt.Errorf("bill id %d is above the envelope limit %d", billID, math.MaxInt64)
	}
	eventID, err := identity.NewUUID()
	if err != nil {
		return outbox.Event{}, err
	}
	documentKey, err := identity.DocumentKey(p.tenantKey, uint64(branchID), identity.DocBill, billID)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(Message{
		DocType:            identity.DocBill,
		ID:                 int64(billID),
		BranchID:           int64(branchID),
		DBName:             p.dbName,
		TenantKey:          p.tenantKey,
		PosID:              ident.PosID,
		BillRequestID:      ident.BillRequestID,
		EventID:            eventID,
		EGSSequenceID:      strconv.FormatUint(uint64(branchID), 10),
		InvoiceUUID:        ident.InvoiceUUID,
		RequestFingerprint: ident.Fingerprint,
	})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("marshal: %w", err)
	}
	return outbox.Event{
		EventID:     eventID,
		DocumentKey: documentKey,
		Subject:     fmt.Sprintf("zatca.%s.%s.%d", identity.DocBill, p.dbName, branchID),
		Payload:     payload,
	}, nil
}

// OnboardBranch asks the daemon to onboard a branch with the OTP from the Fatoora portal.
// Prefer OnboardBranchContext so trace and actor correlation headers propagate over NATS.
func (p *ZatcaPublisher) OnboardBranch(branchID int64, otp string) error {
	return p.OnboardBranchContext(context.Background(), branchID, otp)
}

// OnboardBranchContext asks the daemon to onboard a branch with the OTP from the Fatoora portal
// while propagating W3C traceparent/tracestate/baggage and Afrita x-request-id/x-enduser-id/x-tenant-id
// via strictly case-preserving NATS headers. The OTP is NEVER attached to spans or logs.
func (p *ZatcaPublisher) OnboardBranchContext(ctx context.Context, branchID int64, otp string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.ensureConnected(); err != nil {
		if p != nil && p.dbName != "" {
			return fmt.Errorf("onboarding request %s: %w", onboardSubject(p.dbName, branchID), err)
		}
		return fmt.Errorf("onboarding request: %w", err)
	}
	data, err := json.Marshal(OnboardRequest{DBName: p.dbName, TenantKey: p.tenantKey, BranchID: branchID, OTP: otp})
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	subject := onboardSubject(p.dbName, branchID)

	spanCtx, span := otel.Tracer(observability.ServiceName()).Start(ctx, "nats.request control.zatca.onboard",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", subject),
			attribute.Int64("branch.id", branchID),
			attribute.String("tenant.id", p.tenantKey),
		),
	)
	defer span.End()

	msg := &nats.Msg{
		Subject: subject,
		Data:    data,
		Header:  nats.Header{},
	}
	observability.InjectNATSHeaders(spanCtx, msg.Header, p.tenantKey)

	reqCtx, cancel := context.WithTimeout(spanCtx, onboardTimeout)
	defer cancel()
	reply, err := p.nc.RequestMsgWithContext(reqCtx, msg)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("%w: %v", nats.ErrTimeout, err)
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, "nats onboarding request failed")
		return fmt.Errorf("onboarding request %s: %w", subject, err)
	}
	if err := parseOnboardReply(reply.Data); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "onboarding rejected")
		return err
	}
	log.Printf("[zatca-publisher] onboarding of branch %d accepted", branchID)
	return nil
}

// onboardSubject is the subject of one branch's onboarding request. It sits outside the ZATCA stream (zatca.>), so JetStream
// never stores the request.
func onboardSubject(dbName string, branchID int64) string {
	return fmt.Sprintf("control.zatca.onboard.%s.%d", dbName, branchID)
}

// parseOnboardReply reads the daemon's answer. A refusal is an *OnboardRejectedError.
func parseOnboardReply(data []byte) error {
	var reply OnboardReply
	if err := json.Unmarshal(data, &reply); err != nil {
		return fmt.Errorf("read onboarding reply: %w", err)
	}
	if !reply.Accepted {
		return &OnboardRejectedError{Reason: reply.Error}
	}
	return nil
}

// Publish sends one outbox event. msgID is the event ID, so JetStream drops a repeat of the same event inside
// its duplicate window. Consumers also deduplicate by it.
func (p *ZatcaPublisher) Publish(subject string, data []byte, msgID string) error {
	return p.PublishMsg(context.Background(), subject, data, msgID, outbox.PublishMeta{})
}

// PublishMsg sends one outbox event with case-preserving W3C trace and correlation headers
// so async outbox replay preserves the originating sale trace in zatca-daemon.
func (p *ZatcaPublisher) PublishMsg(ctx context.Context, subject string, data []byte, msgID string, meta outbox.PublishMeta) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.ensureConnected(); err != nil {
		return fmt.Errorf("publish to %s: %w", subject, err)
	}
	if p.js == nil {
		return fmt.Errorf("publish to %s: %w", subject, nats.ErrInvalidConnection)
	}

	pubCtx := ctx
	if meta.Traceparent != "" {
		pubCtx = observability.ContextWithTraceparent(pubCtx, meta.Traceparent)
	}
	if meta.RequestID != "" {
		pubCtx = observability.WithRequestID(pubCtx, meta.RequestID)
	}
	if meta.ActorUserID != nil && *meta.ActorUserID != 0 {
		pubCtx = observability.WithUserID(pubCtx, *meta.ActorUserID)
	}
	if p.tenantKey != "" {
		pubCtx = observability.WithTenantID(pubCtx, p.tenantKey)
	}

	spanCtx, span := otel.Tracer(observability.ServiceName()).Start(pubCtx, "nats.publish "+subject,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", subject),
			attribute.String("messaging.message.id", msgID),
			attribute.String("tenant.id", p.tenantKey),
		),
	)
	defer span.End()

	msg := &nats.Msg{
		Subject: subject,
		Data:    data,
		Header:  nats.Header{},
	}
	observability.InjectNATSHeaders(spanCtx, msg.Header, p.tenantKey)
	// If the outbox persisted a traceparent and no propagator injected one (e.g. OTEL_PROPAGATORS=none),
	// still preserve the originating lowercase traceparent header verbatim.
	if meta.Traceparent != "" && observability.NATSHeaderCarrier(msg.Header).Get("traceparent") == "" {
		observability.NATSHeaderCarrier(msg.Header).Set("traceparent", meta.Traceparent)
	}

	if _, err := p.js.PublishMsg(msg, nats.MsgId(msgID)); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "nats jetstream publish failed")
		return fmt.Errorf("publish to %s: %w", subject, err)
	}
	return nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
