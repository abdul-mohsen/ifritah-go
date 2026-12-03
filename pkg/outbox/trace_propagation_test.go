package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"ifritah/web-service-gin/pkg/observability"

	"github.com/DATA-DOG/go-sqlmock"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type recordingMsgPublisher struct {
	calls []recordedMsgCall
}

type recordedMsgCall struct {
	subject string
	data    string
	msgID   string
	meta    PublishMeta
}

func (r *recordingMsgPublisher) Publish(subject string, data []byte, msgID string) error {
	r.calls = append(r.calls, recordedMsgCall{subject: subject, data: string(data), msgID: msgID})
	return nil
}

func (r *recordingMsgPublisher) PublishMsg(_ context.Context, subject string, data []byte, msgID string, meta PublishMeta) error {
	r.calls = append(r.calls, recordedMsgCall{subject: subject, data: string(data), msgID: msgID, meta: meta})
	return nil
}

func TestAppendPersistsTraceAndActorCorrelationFromContext(t *testing.T) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	const wantTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	}))
	ctx = observability.WithRequestID(ctx, "req-sale-77")
	ctx = observability.WithUserID(ctx, 55)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO outbox").
		WithArgs(
			eventA,
			"acme:7:bill:42",
			"zatca.bill.acme.7",
			json.RawMessage(`{"doc_type":"bill","id":42}`),
			sqlmock.AnyArg(),
			wantTraceparent,
			"req-sale-77",
			sql.NullInt64{Int64: 55, Valid: true},
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Append(ctx, tx, testEvent(eventA)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDrainOnceForwardsPersistedTraceMetaToMsgPublisher(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	now := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)
	const wantTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	cols := []string{
		"id", "event_id", "document_key", "subject", "payload", "status",
		"attempt_count", "next_attempt_at", "lease_owner", "lease_expires_at",
		"last_error", "created_at", "published_at", "updated_at",
		"traceparent", "request_id", "actor_user_id",
	}

	mock.ExpectBegin()
	mock.ExpectQuery(`FROM outbox\s+WHERE status = 'pending'`).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(101), eventA, "acme:7:bill:42", "zatca.bill.acme.7",
			[]byte(`{"doc_type":"bill","id":42}`), "pending",
			uint32(0), now.Add(-time.Minute), nil, nil,
			nil, now.Add(-2*time.Minute), nil, now.Add(-time.Minute),
			wantTP, "req-outbox-1", int64(55),
		))
	mock.ExpectQuery(`FROM outbox\s+WHERE status = 'in_flight'`).
		WillReturnRows(sqlmock.NewRows(cols))
	mock.ExpectExec("UPDATE outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectExec("UPDATE outbox").WillReturnResult(sqlmock.NewResult(0, 1))

	pub := &recordingMsgPublisher{}
	d := &Drainer{
		DB:          sqlDB,
		Publisher:   pub,
		Owner:       "worker-trace",
		BatchSize:   10,
		Lease:       time.Minute,
		MaxAttempts: 3,
		Now:         func() time.Time { return now },
	}

	n, err := d.DrainOnce(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("DrainOnce = %d, %v; want 1, nil", n, err)
	}
	if len(pub.calls) != 1 {
		t.Fatalf("PublishMsg calls = %d; want 1", len(pub.calls))
	}
	got := pub.calls[0]
	if got.meta.Traceparent != wantTP || got.meta.RequestID != "req-outbox-1" || got.meta.ActorUserID == nil || *got.meta.ActorUserID != 55 {
		t.Fatalf("meta = %+v; want traceparent=%q request_id=%q actor=55", got.meta, wantTP, "req-outbox-1")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
