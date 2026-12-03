package audit

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"ifritah/web-service-gin/pkg/observability"

	"github.com/DATA-DOG/go-sqlmock"
	"go.opentelemetry.io/otel/trace"
)

func TestBuildInsertParamsComputesDiffAndRedactsSecrets(t *testing.T) {
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	}))
	ctx = observability.WithRequestID(ctx, "req-audit-1")
	ctx = observability.WithActor(ctx, 19, "superadmin", "admin")
	ctx = observability.WithBranchID(ctx, 3)
	ctx = observability.WithStoreID(ctx, 5)

	params, err := BuildInsertParams(ctx, Entry{
		EntityType: "user",
		EntityID:   "77",
		Action:     "update",
		OldValues: map[string]any{
			"role":                      "employee",
			"is_active":                 true,
			"password":                  "old-secret-pw",
			"zatca_private_key":         "-----BEGIN PRIVATE KEY-----\nOLD\n-----END PRIVATE KEY-----",
			"zatca_compliance_secret":   "old-comp",
			"zatca_production_password": "old-prod",
			"profile": map[string]any{
				"city":  "Riyadh",
				"token": "old-tok",
			},
		},
		NewValues: map[string]any{
			"role":          "manager",
			"is_active":     true,
			"password":      "new-secret-pw",
			"passwd":        "new-passwd",
			"otp":           "654321",
			"authorization": "Bearer eyJ.secret.jwt",
			"cookie":        "session=abc",
			"refresh_token": "ref-xyz",
			"profile": map[string]any{
				"city":   "Jeddah",
				"secret": "nested-secret",
			},
		},
		Reason: "promoted after review with Bearer leakme123",
	})
	if err != nil {
		t.Fatalf("BuildInsertParams: %v", err)
	}

	if !params.ActorUserID.Valid || params.ActorUserID.Int64 != 19 {
		t.Fatalf("ActorUserID = %+v; want 19", params.ActorUserID)
	}
	if params.ActorUsername != "superadmin" || params.ActorRole != "admin" {
		t.Fatalf("actor = (%q, %q); want (superadmin, admin)", params.ActorUsername, params.ActorRole)
	}
	if params.BranchID == nil || *params.BranchID != 3 || params.StoreID == nil || *params.StoreID != 5 {
		t.Fatalf("branch/store = (%v, %v); want (3, 5)", params.BranchID, params.StoreID)
	}
	if params.RequestID == nil || *params.RequestID != "req-audit-1" {
		t.Fatalf("RequestID = %v; want req-audit-1", params.RequestID)
	}
	if !params.TraceID.Valid || params.TraceID.String != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("TraceID = %+v; want 4bf92f3577b34da6a3ce929d0e0e4736", params.TraceID)
	}

	// Verify changed_fields contains ONLY the non-secret differing paths.
	if !params.ChangedFields.Valid {
		t.Fatal("expected non-null changed_fields")
	}
	var changed []string
	if err := json.Unmarshal([]byte(params.ChangedFields.String), &changed); err != nil {
		t.Fatalf("unmarshal changed_fields: %v", err)
	}
	wantChanged := []string{"profile.city", "role"}
	if !reflect.DeepEqual(changed, wantChanged) {
		t.Fatalf("changed_fields = %v; want %v", changed, wantChanged)
	}

	// Verify ZERO secrets appear anywhere in old_values, new_values, changed_fields, or reason.
	combined := params.OldValues.String + params.NewValues.String + params.ChangedFields.String
	if params.Reason != nil {
		combined += *params.Reason
	}
	for _, secret := range []string{
		"old-secret-pw", "new-secret-pw", "new-passwd", "654321",
		"BEGIN PRIVATE KEY", "old-comp", "old-prod", "old-tok",
		"eyJ.secret.jwt", "session=abc", "ref-xyz", "nested-secret", "leakme123",
	} {
		if strings.Contains(combined, secret) {
			t.Errorf("audit record leaked sensitive value %q: %s", secret, combined)
		}
	}
}

func TestRecordExecutesInsideTransactionAndRollsBackAtomically(t *testing.T) {
	t.Run("commits with transaction", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), // actor_user_id
				"admin",          // actor_username
				"admin",          // actor_role
				sqlmock.AnyArg(), // branch_id
				sqlmock.AnyArg(), // store_id
				sqlmock.AnyArg(), // pos_id
				"bill",           // entity_type
				"42",             // entity_id
				"finalize",       // action
				nil,              // old_values
				sqlmock.AnyArg(), // new_values
				sqlmock.AnyArg(), // changed_fields
				nil,              // reason
				sqlmock.AnyArg(), // request_id
				sqlmock.AnyArg(), // trace_id
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		ctx := observability.WithActor(context.Background(), 7, "admin", "admin")
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := Record(ctx, tx, Entry{
			EntityType: "bill",
			EntityID:   "42",
			Action:     "finalize",
			NewValues:  map[string]any{"state": 1},
		}); err != nil {
			t.Fatalf("Record: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("failure rolls back caller transaction", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO audit_logs").WillReturnError(errors.New("disk full"))
		mock.ExpectRollback()

		tx, err := sqlDB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		err = Record(context.Background(), tx, Entry{
			EntityType: "cash_voucher",
			EntityID:   "9",
			Action:     "post",
		})
		if err == nil {
			t.Fatal("expected error from Record")
		}
		if rbErr := tx.Rollback(); rbErr != nil {
			t.Fatalf("Rollback: %v", rbErr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRecordValidation(t *testing.T) {
	if err := Record(context.Background(), nil, Entry{EntityType: "bill", EntityID: "1", Action: "create"}); err == nil {
		t.Fatal("expected error for nil execer")
	}
	if _, err := BuildInsertParams(context.Background(), Entry{EntityType: "", EntityID: "1", Action: "create"}); err == nil {
		t.Fatal("expected error for missing entity_type")
	}
	// Malformed trace_id should be ignored (stored as NULL) rather than overflowing CHAR(32).
	params, err := BuildInsertParams(context.Background(), Entry{
		EntityType: "bill",
		EntityID:   "1",
		Action:     "create",
		TraceID:    "not-a-valid-hex-trace-id",
	})
	if err != nil {
		t.Fatalf("BuildInsertParams: %v", err)
	}
	if params.TraceID.Valid {
		t.Fatalf("expected invalid trace_id to be NULL, got %+v", params.TraceID)
	}
}
