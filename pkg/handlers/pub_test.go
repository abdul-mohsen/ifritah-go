package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ifritah/web-service-gin/pkg/observability"
	"ifritah/web-service-gin/pkg/outbox"

	"github.com/gin-gonic/gin"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// The envelope a bill sends is the contract the daemon reads. It has these fields, and no tenant_id.
func TestBillEventCarriesTheCanonicalEnvelope(t *testing.T) {
	p := &ZatcaPublisher{tenantKey: "acme", dbName: "acme_db"}
	ident := billIdentity{
		PosID:         "pos-1",
		BillRequestID: "3f2b9c1e-7a4d-4e8b-9c21-5d0e6f7a8b9c",
		InvoiceUUID:   "7c9e6679-7425-40de-944b-e07fc1f90ae7",
		Fingerprint:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	event, err := p.BillEvent(42, 7, ident)
	if err != nil {
		t.Fatal(err)
	}
	if event.DocumentKey != "acme:7:bill:42" || event.Subject != "zatca.bill.acme_db.7" {
		t.Fatalf("event key %q and subject %q; want acme:7:bill:42 and zatca.bill.acme_db.7", event.DocumentKey, event.Subject)
	}

	var envelope map[string]any
	if err := json.Unmarshal(event.Payload, &envelope); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"doc_type":            "bill",
		"id":                  float64(42),
		"branch_id":           float64(7),
		"db_name":             "acme_db",
		"tenant_key":          "acme",
		"pos_id":              ident.PosID,
		"bill_request_id":     ident.BillRequestID,
		"event_id":            event.EventID,
		"egs_sequence_id":     "7",
		"invoice_uuid":        ident.InvoiceUUID,
		"request_fingerprint": ident.Fingerprint,
	}
	if len(envelope) != len(want) {
		t.Fatalf("envelope has %d fields %v; want %d", len(envelope), envelope, len(want))
	}
	for field, value := range want {
		if envelope[field] != value {
			t.Errorf("envelope %s = %v; want %v", field, envelope[field], value)
		}
	}
	if len(event.EventID) != 36 {
		t.Errorf("event id %q is not a UUID", event.EventID)
	}
}

// The envelope's id is a signed 64-bit integer, so a bill id above that limit cannot be sent.
func TestBillEventRefusesAnIDTheEnvelopeCannotCarry(t *testing.T) {
	p := &ZatcaPublisher{tenantKey: "acme", dbName: "acme_db"}
	if _, err := p.BillEvent(math.MaxInt64+1, 7, billIdentity{}); err == nil {
		t.Fatal("BillEvent accepted a bill id above the signed 64-bit envelope limit")
	}
	if _, err := p.BillEvent(math.MaxInt64, 7, billIdentity{}); err != nil {
		t.Fatalf("BillEvent refused the largest envelope id: %v", err)
	}
}

// The daemon can start and the outbox can keep working while NATS is down. NATS is not contacted at startup.
func TestNewZATCAPublisherStartsWhileNATSIsDown(t *testing.T) {
	t.Setenv("DBNAME", "acme_db")
	t.Setenv("NATS_URL", "nats://127.0.0.1:1")
	t.Setenv("NATS_USER", "")
	t.Setenv("NATS_PASSWORD", "")

	p, err := NewZATCAPublisher("acme")
	if err != nil {
		t.Fatalf("NewZATCAPublisher with NATS down = %v; want the backend to start", err)
	}
	p.Close()
}

func TestNATSAuthOptionsRequireUsernameAndPasswordTogether(t *testing.T) {
	if _, err := natsAuthOptions("", "secret"); err == nil {
		t.Fatal("NATS password without username was accepted")
	}
	if _, err := natsAuthOptions("zatca_daemon", ""); err == nil {
		t.Fatal("NATS username without password was accepted")
	}
	if options, err := natsAuthOptions("", ""); err != nil || len(options) != 0 {
		t.Fatalf("empty NATS auth = (%d options, %v); want no auth options", len(options), err)
	}
	if options, err := natsAuthOptions("zatca_daemon", "secret"); err != nil || len(options) != 1 {
		t.Fatalf("configured NATS auth = (%d options, %v); want one auth option", len(options), err)
	}
}

// The daemon decodes the same two fixtures (zatca_integration queue/testdata). The tests below are the backend's half of
// that contract: the envelope and the onboarding request must marshal to exactly those fields.
func readJSONFixture(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func marshalFields(t *testing.T, v any) map[string]any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestBillEnvelopeMatchesTheContractFixture(t *testing.T) {
	got := marshalFields(t, Message{
		DocType:            "bill",
		ID:                 42,
		BranchID:           7,
		DBName:             "tenant_acme",
		TenantKey:          "acme-0001",
		PosID:              "pos-1",
		BillRequestID:      "3f2b9c1e-7a4d-4e8b-9c21-5d0e6f7a8b9c",
		EventID:            "9b1d2c3e-4f5a-4b6c-8d7e-0f1a2b3c4d5e",
		EGSSequenceID:      "7",
		InvoiceUUID:        "0c4f7a1e-2b3d-4e5f-8a9b-1c2d3e4f5a6b",
		RequestFingerprint: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	if want := readJSONFixture(t, "bill_envelope.json"); !reflect.DeepEqual(got, want) {
		t.Fatalf("envelope = %v; want the contract fixture %v", got, want)
	}
}

func TestOnboardRequestMatchesTheContractFixture(t *testing.T) {
	got := marshalFields(t, OnboardRequest{DBName: "tenant_acme", TenantKey: "acme-0001", BranchID: 7, OTP: "123456"})
	if want := readJSONFixture(t, "onboard_request.json"); !reflect.DeepEqual(got, want) {
		t.Fatalf("onboarding request = %v; want the contract fixture %v", got, want)
	}
}

func TestOnboardReplyRefusalIsReportedWithTheDaemonsReason(t *testing.T) {
	if err := parseOnboardReply([]byte(`{"accepted":true}`)); err != nil {
		t.Fatalf("an accepted reply = %v", err)
	}
	err := parseOnboardReply([]byte(`{"accepted":false,"error":"onboarding of this branch is already running"}`))
	var rejected *OnboardRejectedError
	if !errors.As(err, &rejected) || rejected.Reason != "onboarding of this branch is already running" {
		t.Fatalf("refusal = %v; want an OnboardRejectedError with the daemon's reason", err)
	}
}

func TestOnboardingErrorsReachTheOperatorWithTheirStatus(t *testing.T) {
	const (
		wantUnavailableDetail = "ZATCA service is currently unavailable; please try again once the ZATCA daemon is running"
		wantAuthDetail        = "ZATCA service NATS authentication failed"
		wantInternalDetail    = "failed to submit ZATCA onboarding request"
	)

	cases := map[string]struct {
		err        error
		status     int
		wantDetail string
	}{
		"refused by the daemon": {
			err:        &OnboardRejectedError{Reason: "onboarding of this branch is already running"},
			status:     http.StatusUnprocessableEntity,
			wantDetail: "onboarding of this branch is already running",
		},
		"no daemon answers": {
			err:        nats.ErrNoResponders,
			status:     http.StatusServiceUnavailable,
			wantDetail: "ZATCA daemon has no onboarding responder on the configured NATS server",
		},
		"the daemon is slow": {
			err:        nats.ErrTimeout,
			status:     http.StatusServiceUnavailable,
			wantDetail: "ZATCA daemon did not respond before the onboarding request timed out",
		},
		"nats authorization violation": {
			err:        nats.ErrAuthorization,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantAuthDetail,
		},
		"nats reconnecting with auth error": {
			err:        fmt.Errorf("onboarding request: %w", wrapNATSAuthContext(nats.ErrConnectionReconnecting, nats.ErrAuthorization)),
			status:     http.StatusServiceUnavailable,
			wantDetail: wantAuthDetail,
		},
		"nats auth expired": {
			err:        nats.ErrAuthExpired,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantAuthDetail,
		},
		"nats auth revoked": {
			err:        nats.ErrAuthRevoked,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantAuthDetail,
		},
		"nats permission violation": {
			err:        nats.ErrPermissionViolation,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantAuthDetail,
		},
		"nats disconnected": {
			err:        nats.ErrDisconnected,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"nats reconnecting": {
			err:        nats.ErrConnectionReconnecting,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"nats closed": {
			err:        nats.ErrConnectionClosed,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"nats draining": {
			err:        nats.ErrConnectionDraining,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"nats no servers": {
			err:        nats.ErrNoServers,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"nats reconnect buffer exceeded": {
			err:        nats.ErrReconnectBufExceeded,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"nats invalid connection": {
			err:        nats.ErrInvalidConnection,
			status:     http.StatusServiceUnavailable,
			wantDetail: wantUnavailableDetail,
		},
		"anything else": {
			err:        errors.New("connection reset"),
			status:     http.StatusInternalServerError,
			wantDetail: wantInternalDetail,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			writeOnboardError(c, tc.err)
			if c.Writer.Status() != tc.status {
				t.Fatalf("status = %d; want %d", c.Writer.Status(), tc.status)
			}
			var response map[string]string
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode response: %v (body=%q)", err, recorder.Body.String())
			}
			if response["detail"] != tc.wantDetail {
				t.Fatalf("detail = %q; want %q", response["detail"], tc.wantDetail)
			}
		})
	}
}

func TestOnboardBranchZatcaReturns503WhenPublisherIsNilOrClosed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	callHandler := func(pub *ZatcaPublisher) *httptest.ResponseRecorder {
		h := handler{pub: pub}
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: "7"}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/branch/7/zatca/onboard", bytes.NewBufferString(`{"otp":"123456"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		h.OnboardBranchZatca(c)
		return recorder
	}

	t.Run("nil publisher", func(t *testing.T) {
		recorder := callHandler(nil)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d; want %d (body=%q)", recorder.Code, http.StatusServiceUnavailable, recorder.Body.String())
		}
		var response map[string]string
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if response["detail"] == "" {
			t.Fatal("expected non-empty JSON detail")
		}
	})

	t.Run("closed publisher", func(t *testing.T) {
		addr := reserveUnusedLoopbackAddr(t)
		p, err := newZATCAPublisher("nats://"+addr, "acme_db", "acme", "", "", nats.ReconnectWait(50*time.Millisecond), nats.ReconnectJitter(0, 0))
		if err != nil {
			t.Fatalf("newZATCAPublisher: %v", err)
		}
		p.Close()

		recorder := callHandler(p)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d; want %d (body=%q)", recorder.Code, http.StatusServiceUnavailable, recorder.Body.String())
		}
		var response map[string]string
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if response["detail"] == "" {
			t.Fatal("expected non-empty JSON detail")
		}
	})
}

func TestOnboardBranchFailsFastAndDoesNotReplayOTPWhileNATSIsDown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	addr := reserveUnusedLoopbackAddr(t)

	p, err := newZATCAPublisher("nats://"+addr, "acme_db", "acme", "", "", nats.ReconnectWait(25*time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatalf("newZATCAPublisher: %v", err)
	}
	defer p.Close()

	// Calling OnboardBranch while NATS is down must fail fast without waiting for onboardTimeout.
	start := time.Now()
	err = p.OnboardBranch(7, "123456")
	elapsed := time.Since(start)
	if !errors.Is(err, nats.ErrConnectionReconnecting) {
		t.Fatalf("OnboardBranch while NATS down = %v; want wrapped ErrConnectionReconnecting", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("OnboardBranch took %s while NATS down; want fail-fast (< 1s)", elapsed)
	}

	// Verify HTTP handler maps it to 503 JSON quickly as well.
	h := handler{pub: p}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: "7"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/branch/7/zatca/onboard", bytes.NewBufferString(`{"otp":"123456"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.OnboardBranchZatca(c)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("handler status = %d; want 503 (body=%q)", recorder.Code, recorder.Body.String())
	}

	// Bring a NATS server up on the same address; no previously failed OTP may be replayed.
	srv := startFakeNATSServer(t, addr, `{"accepted":true}`)
	defer srv.Close()

	waitForCondition(t, 3*time.Second, func() bool { return p.nc.IsConnected() }, "NATS client did not connect after server came up")
	time.Sleep(100 * time.Millisecond)

	if pubs := srv.published(); len(pubs) != 0 {
		t.Fatalf("stale OTP request was replayed after reconnect: %+v", pubs)
	}

	// Once connected, a fresh onboarding request succeeds normally.
	if err := p.OnboardBranch(7, "654321"); err != nil {
		t.Fatalf("OnboardBranch after reconnect = %v; want nil", err)
	}
	pubs := srv.published()
	if len(pubs) != 1 || pubs[0].subject != "control.zatca.onboard.acme_db.7" {
		t.Fatalf("published after reconnect = %+v; want 1 publish to control.zatca.onboard.acme_db.7", pubs)
	}
	var req OnboardRequest
	if err := json.Unmarshal(pubs[0].payload, &req); err != nil {
		t.Fatalf("unmarshal published request: %v", err)
	}
	if req.OTP != "654321" {
		t.Fatalf("published OTP = %q; want 654321", req.OTP)
	}
}

func TestPublishFailsFastWhileNATSIsDownWithoutBuffering(t *testing.T) {
	addr := reserveUnusedLoopbackAddr(t)

	p, err := newZATCAPublisher("nats://"+addr, "acme_db", "acme", "", "", nats.ReconnectWait(25*time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatalf("newZATCAPublisher: %v", err)
	}
	defer p.Close()

	start := time.Now()
	err = p.Publish("zatca.bill.acme_db.7", []byte(`{"id":42}`), "9b1d2c3e-4f5a-4b6c-8d7e-0f1a2b3c4d5e")
	elapsed := time.Since(start)
	if !errors.Is(err, nats.ErrConnectionReconnecting) {
		t.Fatalf("Publish while NATS down = %v; want wrapped ErrConnectionReconnecting", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("Publish took %s while NATS down; want fail-fast (< 1s)", elapsed)
	}

	srv := startFakeNATSServer(t, addr, "")
	defer srv.Close()

	waitForCondition(t, 3*time.Second, func() bool { return p.nc.IsConnected() }, "NATS client did not connect after server came up")
	time.Sleep(100 * time.Millisecond)

	if pubs := srv.published(); len(pubs) != 0 {
		t.Fatalf("disconnected outbox publish was buffered and flushed on reconnect: %+v", pubs)
	}
}

func TestNewZATCAPublisherRecoversAfterTransientAuthError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv := startFakeNATSServer(t, "127.0.0.1:0", `{"accepted":true}`)
	defer srv.Close()
	srv.rejectAuth.Store(true)

	p, err := newZATCAPublisher("nats://"+srv.addr, "acme_db", "acme", "zatca_daemon", "secret", nats.ReconnectWait(25*time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatalf("newZATCAPublisher with transient auth rejection = %v; want non-fatal startup", err)
	}
	defer p.Close()

	// Wait for at least 3 rejected attempts (nats.go defaults to permanently closing on the 2nd)
	// and for the client to record the auth error.
	waitForCondition(t, 3*time.Second, func() bool {
		return srv.authRejects.Load() >= 3 && errors.Is(p.nc.LastError(), nats.ErrAuthorization)
	}, "expected at least 3 rejected NATS auth attempts with recorded ErrAuthorization")
	if status := p.nc.Status(); status == nats.CLOSED {
		t.Fatalf("NATS connection permanently closed after auth errors (status=%v); IgnoreAuthErrorAbort should keep reconnecting", status)
	}

	err = p.OnboardBranch(7, "123456")
	if !errors.Is(err, nats.ErrAuthorization) {
		t.Fatalf("OnboardBranch during NATS auth failure = %v; want wrapped ErrAuthorization", err)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	writeOnboardError(c, err)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d; want 503", recorder.Code)
	}
	var response map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response["detail"] != "ZATCA service NATS authentication failed" {
		t.Fatalf("detail = %q; want auth failure detail", response["detail"])
	}

	// Allow authentication and confirm automatic recovery without recreating the publisher.
	srv.rejectAuth.Store(false)
	waitForCondition(t, 3*time.Second, func() bool { return p.nc.IsConnected() }, "NATS client did not recover after auth became valid")

	if err := p.OnboardBranch(7, "654321"); err != nil {
		t.Fatalf("OnboardBranch after auth recovery = %v; want nil", err)
	}
}

func TestOnboardBranchContextPropagatesLowercaseNATSHeadersWithoutOTPInSpans(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	shutdown, err := observability.InitWithOptions(context.Background(), observability.Options{
		LogWriter:    &bytes.Buffer{},
		ServiceName:  "ifritah-backend-test",
		TenantID:     "acme",
		SpanExporter: exporter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	srv := startFakeNATSServer(t, "127.0.0.1:0", `{"accepted":true}`)
	defer srv.Close()

	p, err := newZATCAPublisher("nats://"+srv.addr, "acme_db", "acme", "", "", nats.ReconnectWait(25*time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	waitForCondition(t, 3*time.Second, func() bool { return p.nc.IsConnected() }, "NATS client did not connect")

	const wantTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	tid, _ := trace.TraceIDFromHex(wantTraceID)
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ts, _ := trace.ParseTraceState("vendor=abc")
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
		TraceState: ts,
		Remote:     true,
	}))
	m, _ := baggage.NewMember("tenant", "acme")
	bag, _ := baggage.New(m)
	ctx = baggage.ContextWithBaggage(ctx, bag)
	ctx = observability.WithRequestID(ctx, "req-onboard-42")
	ctx = observability.WithUserID(ctx, 17)

	if err := p.OnboardBranchContext(ctx, 7, "654321"); err != nil {
		t.Fatalf("OnboardBranchContext: %v", err)
	}

	pubs := srv.published()
	if len(pubs) != 1 {
		t.Fatalf("published = %d; want 1", len(pubs))
	}
	rawHdr := pubs[0].rawHeaders
	for _, want := range []string{
		"\r\ntraceparent: 00-" + wantTraceID + "-",
		"\r\ntracestate: vendor=abc\r\n",
		"\r\nbaggage: tenant=acme\r\n",
		"\r\nx-request-id: req-onboard-42\r\n",
		"\r\nx-enduser-id: 17\r\n",
		"\r\nx-tenant-id: acme\r\n",
	} {
		if !strings.Contains(rawHdr, want) {
			t.Errorf("NATS HPUB headers missing %q:\n%s", want, rawHdr)
		}
	}
	for _, forbidden := range []string{"Traceparent:", "Tracestate:", "Baggage:", "X-Request-Id:", "X-Enduser-Id:", "X-Tenant-Id:"} {
		if strings.Contains(rawHdr, forbidden) {
			t.Errorf("NATS HPUB header key was canonicalized (%s):\n%s", forbidden, rawHdr)
		}
	}

	// Verify OTP never appears in any exported OTel span attribute.
	for _, sp := range exporter.GetSpans() {
		for _, kv := range sp.Attributes {
			if strings.Contains(strings.ToLower(string(kv.Key)), "otp") || strings.Contains(kv.Value.Emit(), "654321") {
				t.Fatalf("OTP leaked onto span attribute %s=%s", kv.Key, kv.Value.Emit())
			}
		}
	}
}

func TestPublishMsgPropagatesOutboxTraceAndCorrelationHeaders(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	shutdown, err := observability.InitWithOptions(context.Background(), observability.Options{
		LogWriter:    &bytes.Buffer{},
		ServiceName:  "ifritah-backend-test",
		TenantID:     "acme",
		SpanExporter: exporter,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	srv := startFakeNATSServer(t, "127.0.0.1:0", "")
	defer srv.Close()

	p, err := newZATCAPublisher("nats://"+srv.addr, "acme_db", "acme", "", "", nats.ReconnectWait(25*time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	waitForCondition(t, 3*time.Second, func() bool { return p.nc.IsConnected() }, "NATS client did not connect")

	const (
		origTraceID = "11223344556677889900aabbccddeeff"
		origTP      = "00-" + origTraceID + "-00f067aa0ba902b7-01"
		eventID     = "9b1d2c3e-4f5a-4b6c-8d7e-0f1a2b3c4d5e"
	)
	actor := int64(23)
	err = p.PublishMsg(context.Background(), "zatca.bill.acme_db.7", []byte(`{"id":42}`), eventID, outbox.PublishMeta{
		Traceparent: origTP,
		RequestID:   "req-sale-outbox-9",
		ActorUserID: &actor,
	})
	if err != nil {
		t.Fatalf("PublishMsg: %v", err)
	}

	pubs := srv.published()
	if len(pubs) != 1 {
		t.Fatalf("published = %d; want 1", len(pubs))
	}
	rawHdr := pubs[0].rawHeaders
	for _, want := range []string{
		"\r\ntraceparent: 00-" + origTraceID + "-",
		"\r\nx-request-id: req-sale-outbox-9\r\n",
		"\r\nx-enduser-id: 23\r\n",
		"\r\nx-tenant-id: acme\r\n",
		"Nats-Msg-Id: " + eventID + "\r\n",
	} {
		if !strings.Contains(rawHdr, want) {
			t.Errorf("JetStream HPUB headers missing %q:\n%s", want, rawHdr)
		}
	}
	if strings.Contains(rawHdr, "Traceparent:") {
		t.Errorf("JetStream HPUB header canonicalized Traceparent:\n%s", rawHdr)
	}
}

func reserveUnusedLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

type fakeNATSPub struct {
	subject    string
	rawHeaders string
	payload    []byte
}

type fakeNATSServer struct {
	ln           net.Listener
	addr         string
	onboardReply string
	rejectAuth   atomic.Bool
	authRejects  atomic.Int32

	mu    sync.Mutex
	pubs  []fakeNATSPub
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

func startFakeNATSServer(t *testing.T, addr, onboardReply string) *fakeNATSServer {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen fake NATS on %s: %v", addr, err)
	}
	s := &fakeNATSServer{
		ln:           ln,
		addr:         ln.Addr().String(),
		onboardReply: onboardReply,
		conns:        make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s
}

func (s *fakeNATSServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *fakeNATSServer) published() []fakeNATSPub {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]fakeNATSPub, len(s.pubs))
	copy(out, s.pubs)
	return out
}

func (s *fakeNATSServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go s.serveConn(conn)
	}
}

func (s *fakeNATSServer) serveConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	info := fmt.Sprintf("INFO {\"server_id\":\"TEST\",\"version\":\"2.10.0\",\"proto\":1,\"max_payload\":1048576,\"headers\":true,\"auth_required\":%t}\r\n", s.rejectAuth.Load())
	if _, err := io.WriteString(conn, info); err != nil {
		return
	}

	r := bufio.NewReader(conn)
	var inboxSID string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "CONNECT"):
			if s.rejectAuth.Load() {
				s.authRejects.Add(1)
				_, _ = io.WriteString(conn, "-ERR 'Authorization Violation'\r\n")
				return
			}
		case line == "PING":
			if _, err := io.WriteString(conn, "PONG\r\n"); err != nil {
				return
			}
		case strings.HasPrefix(line, "SUB "):
			fields := strings.Fields(line)
			if len(fields) >= 3 && strings.HasPrefix(fields[1], "_INBOX.") {
				inboxSID = fields[len(fields)-1]
			}
		case strings.HasPrefix(line, "PUB "):
			fields := strings.Fields(line)
			if len(fields) < 3 {
				return
			}
			subj := fields[1]
			var reply string
			sizeIdx := 2
			if len(fields) == 4 {
				reply = fields[2]
				sizeIdx = 3
			}
			n, err := strconv.Atoi(fields[sizeIdx])
			if err != nil {
				return
			}
			buf := make([]byte, n+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			payload := append([]byte(nil), buf[:n]...)
			s.mu.Lock()
			s.pubs = append(s.pubs, fakeNATSPub{subject: subj, payload: payload})
			s.mu.Unlock()
			if reply != "" && s.onboardReply != "" && inboxSID != "" && strings.HasPrefix(subj, "control.zatca.onboard.") {
				msg := fmt.Sprintf("MSG %s %s %d\r\n%s\r\n", reply, inboxSID, len(s.onboardReply), s.onboardReply)
				if _, err := io.WriteString(conn, msg); err != nil {
					return
				}
			}
		case strings.HasPrefix(line, "HPUB "):
			// HPUB <subject> [reply-to] <#header-bytes> <#total-bytes>
			fields := strings.Fields(line)
			if len(fields) < 4 {
				return
			}
			subj := fields[1]
			var reply string
			hdrLenIdx := 2
			totalLenIdx := 3
			if len(fields) == 5 {
				reply = fields[2]
				hdrLenIdx = 3
				totalLenIdx = 4
			}
			hdrLen, err := strconv.Atoi(fields[hdrLenIdx])
			if err != nil {
				return
			}
			totalLen, err := strconv.Atoi(fields[totalLenIdx])
			if err != nil || hdrLen > totalLen {
				return
			}
			buf := make([]byte, totalLen+2)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			rawHeaders := string(buf[:hdrLen])
			payload := append([]byte(nil), buf[hdrLen:totalLen]...)
			s.mu.Lock()
			s.pubs = append(s.pubs, fakeNATSPub{subject: subj, rawHeaders: rawHeaders, payload: payload})
			s.mu.Unlock()
			if reply != "" && s.onboardReply != "" && inboxSID != "" && strings.HasPrefix(subj, "control.zatca.onboard.") {
				msg := fmt.Sprintf("MSG %s %s %d\r\n%s\r\n", reply, inboxSID, len(s.onboardReply), s.onboardReply)
				if _, err := io.WriteString(conn, msg); err != nil {
					return
				}
			}
			if reply != "" && inboxSID != "" && strings.HasPrefix(subj, "zatca.") {
				ack := `{"stream":"ZATCA","seq":1}`
				msg := fmt.Sprintf("MSG %s %s %d\r\n%s\r\n", reply, inboxSID, len(ack), ack)
				if _, err := io.WriteString(conn, msg); err != nil {
					return
				}
			}
		}
	}
}
