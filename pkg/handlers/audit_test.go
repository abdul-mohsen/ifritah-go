package handlers

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/observability"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/nats-io/nats.go"
)

func auditLogRowColumns() []string {
	return []string{
		"id", "occurred_at", "actor_user_id", "actor_username", "actor_role",
		"branch_id", "store_id", "pos_id", "entity_type", "entity_id", "action",
		"old_values", "new_values", "changed_fields", "reason", "request_id", "trace_id",
	}
}

func newAuditTestRouter(h *handler, role string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("user_id", int64(7))
		c.Set("userId", int64(7))
		c.Set("username", "tester")
		c.Set("user_role", role)
		c.Set("decoded_jwt", &model.Claims{Id: 7, Username: "tester", Role: role})
		c.Request = c.Request.WithContext(observability.WithActor(c.Request.Context(), 7, "tester", role))
		c.Next()
	})
	admin := RequireAdmin()
	r.GET("/api/v2/audit-logs", admin, h.ListAuditLogs)
	return r
}

func TestListAuditLogsRoleAccessAndReadOnly(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	h := New(sqlDB, db.New(sqlDB), nil)

	for _, forbiddenRole := range []string{RoleEmployee, RoleManager} {
		t.Run(forbiddenRole+" is forbidden", func(t *testing.T) {
			r := newAuditTestRouter(&h, forbiddenRole)
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v2/audit-logs", nil)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("role %s status = %d; want 403", forbiddenRole, w.Code)
			}
		})
	}

	t.Run("mutating methods are not registered (read-only)", func(t *testing.T) {
		r := newAuditTestRouter(&h, RoleAdmin)
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(method, "/api/v2/audit-logs", nil)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s /api/v2/audit-logs = %d; want 404 or 405", method, w.Code)
			}
		}
	})

	t.Run("admin queries with filters and cursor pagination", func(t *testing.T) {
		ts := time.Date(2026, 12, 3, 18, 30, 0, 123456000, time.UTC)
		rows := sqlmock.NewRows(auditLogRowColumns()).
			AddRow(
				uint64(102), ts, int64(7), "tester", RoleAdmin,
				uint64(3), uint64(1), "pos-1", "bill", "42", "finalize",
				nil, []byte(`{"state":1}`), []byte(`["state"]`), nil, "req-1", "4bf92f3577b34da6a3ce929d0e0e4736",
			).
			AddRow(
				uint64(101), ts.Add(-time.Minute), int64(7), "tester", RoleAdmin,
				uint64(3), uint64(1), nil, "bill", "42", "create_draft",
				nil, []byte(`{"state":0}`), []byte(`["state"]`), nil, "req-0", nil,
			)

		mock.ExpectQuery(`FROM audit_logs`).
			WithArgs(
				"bill", "bill",
				"42", "42",
				int64(7), int64(7),
				"finalize", "finalize",
				uint64(3), uint64(3),
				sqlmock.AnyArg(), sqlmock.AnyArg(),
				sqlmock.AnyArg(), sqlmock.AnyArg(),
				"4bf92f3577b34da6a3ce929d0e0e4736", "4bf92f3577b34da6a3ce929d0e0e4736",
				uint64(200), uint64(200),
				int32(2), // limit+1
			).
			WillReturnRows(rows)

		r := newAuditTestRouter(&h, RoleAdmin)
		w := httptest.NewRecorder()
		url := "/api/v2/audit-logs?entity_type=bill&entity_id=42&actor_user_id=7&action=finalize&branch_id=3&from=2026-12-01&to=2026-12-04&trace_id=4bf92f3577b34da6a3ce929d0e0e4736&before_id=200&limit=1"
		req := httptest.NewRequest(http.MethodGet, url, nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var resp auditLogListResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if len(resp.Items) != 1 || !resp.HasMore || resp.NextBeforeID == nil || *resp.NextBeforeID != 102 {
			t.Fatalf("unexpected pagination response: %+v", resp)
		}
		item := resp.Items[0]
		if item.ActorUserID == nil || *item.ActorUserID != 7 || item.TraceID == nil || *item.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
			t.Fatalf("unexpected item fields: %+v", item)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestListAuditLogsRejectsInvalidQueryParameters(t *testing.T) {
	sqlDB, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	h := New(sqlDB, db.New(sqlDB), nil)
	r := newAuditTestRouter(&h, RoleAdmin)

	badQueries := []string{
		"?limit=0",
		"?limit=201",
		"?limit=abc",
		"?actor_user_id=-1",
		"?branch_id=0",
		"?before_id=bad",
		"?from=not-a-date",
		"?to=not-a-date",
		"?from=2026-12-05T00:00:00Z&to=2026-12-01T00:00:00Z",
	}
	for _, q := range badQueries {
		t.Run(q, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v2/audit-logs"+q, nil)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("GET /api/v2/audit-logs%s = %d; want 400 (body=%s)", q, w.Code, w.Body.String())
			}
		})
	}
}

// noSecretArg verifies that no forbidden secret substring ever appears in a bound SQL argument.
type noSecretArg struct {
	forbidden []string
}

func (m noSecretArg) Match(v driver.Value) bool {
	var text string
	switch x := v.(type) {
	case nil:
		return true
	case string:
		text = x
	case []byte:
		text = string(x)
	default:
		return true
	}
	for _, f := range m.forbidden {
		if f != "" && strings.Contains(text, f) {
			return false
		}
	}
	return true
}

func TestDeleteBillDetailWritesAuditLogInTransactionAndRollsBackOnAuditError(t *testing.T) {
	t.Run("commits draft delete with audit log", func(t *testing.T) {
		h, mock := newSaleTestHandler(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT state FROM bill WHERE id = \?`).
			WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(0))
		mock.ExpectQuery(`SELECT COALESCE\(value, 'disable'\)`).
			WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("disable"))
		mock.ExpectExec("UPDATE bill SET state = -1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), "cashier", sqlmock.AnyArg(),
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				"bill", "42", "delete",
				`{"state":0}`, `{"state":-1}`, `["state"]`,
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		w := runSaleRequest(t, h.DeleteBillDetail, "/bill/42", "", gin.Params{{Key: "id", Value: "42"}})
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200", w.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rolls back if audit insert fails", func(t *testing.T) {
		h, mock := newSaleTestHandler(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT state FROM bill WHERE id = \?`).
			WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(0))
		mock.ExpectQuery(`SELECT COALESCE\(value, 'disable'\)`).
			WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("disable"))
		mock.ExpectExec("UPDATE bill SET state = -1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WillReturnError(errors.New("audit write failure"))
		mock.ExpectRollback()

		w := runSaleRequest(t, h.DeleteBillDetail, "/bill/42", "", gin.Params{{Key: "id", Value: "42"}})
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d; want 500", w.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOnboardBranchZatcaAuditsWithoutPersistingOTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	srv := startFakeNATSServer(t, "127.0.0.1:0", `{"accepted":true}`)
	defer srv.Close()

	pub, err := newZATCAPublisher("nats://"+srv.addr, "acme_db", "acme", "", "", nats.ReconnectWait(25*time.Millisecond), nats.ReconnectJitter(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	waitForCondition(t, 3*time.Second, func() bool { return pub.nc.IsConnected() }, "NATS client did not connect")

	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	noOTP := noSecretArg{forbidden: []string{"654321", "otp"}}
	mock.ExpectExec("INSERT INTO audit_logs").
		WithArgs(
			sqlmock.AnyArg(), "admin", "admin",
			uint64(7), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"branch_zatca_config", "7", "onboard_request",
			noOTP, noOTP, noOTP,
			noOTP, sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	h := New(sqlDB, db.New(sqlDB), pub)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "7"}}
	c.Set("decoded_jwt", &model.Claims{Id: 1, Username: "admin", Role: RoleAdmin})
	c.Set("user_role", RoleAdmin)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/branch/7/zatca/onboard", bytes.NewBufferString(`{"otp":"654321"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.OnboardBranchZatca(c)
	c.Writer.WriteHeaderNow()

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("audit expectation failed (possible OTP leak): %v", err)
	}
}

func TestUserAdminMutationsAuditWithoutLeakingPasswords(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("CreateUser redacts password", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		companyID := int64(2)
		noPass := noSecretArg{forbidden: []string{"SuperSecretPass123!", "$2a$", "$2b$"}}

		mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM user WHERE username").
			WithArgs("newcashier").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM user WHERE email").
			WithArgs("cashier@example.com").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO user").
			WillReturnResult(sqlmock.NewResult(99, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), "admin", "admin",
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				"user", "99", "create",
				noPass, noPass, noPass,
				noPass, sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		h := New(sqlDB, db.New(sqlDB), nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("decoded_jwt", &model.Claims{Id: 1, Username: "admin", Role: RoleAdmin})
		c.Set("user_role", RoleAdmin)
		body, _ := json.Marshal(map[string]any{
			"username":   "newcashier",
			"password":   "SuperSecretPass123!",
			"role":       "employee",
			"email":      "cashier@example.com",
			"company_id": companyID,
		})
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/user", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		h.CreateUser(c)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d; want 201 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("AdminResetUserPassword redacts new password", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		noPass := noSecretArg{forbidden: []string{"ResetSecret999!", "$2a$", "$2b$"}}

		mock.ExpectBegin()
		mock.ExpectExec("UPDATE user SET password").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), "admin", "admin",
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				"user", "55", "reset_password",
				noPass, noPass, noPass,
				noPass, sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("DELETE FROM refresh_token").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		h := New(sqlDB, db.New(sqlDB), nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "55"}}
		c.Set("decoded_jwt", &model.Claims{Id: 1, Username: "admin", Role: RoleAdmin})
		c.Set("user_role", RoleAdmin)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/user/55/password", strings.NewReader(`{"new_password":"ResetSecret999!"}`))
		c.Request.Header.Set("Content-Type", "application/json")

		h.AdminResetUserPassword(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestApproveAndPostCashVoucherAuditInTransaction(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("ApproveCashVoucher audits 0->1 transition", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectQuery(`SELECT state FROM cash_voucher`).
			WithArgs(12, int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec(`UPDATE cash_voucher SET state = 1`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), "mgr", "manager",
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				"cash_voucher", "12", "approve",
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		h := New(sqlDB, db.New(sqlDB), nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "12"}}
		c.Set("decoded_jwt", &model.Claims{Id: 7, Username: "mgr", Role: RoleManager})
		c.Set("user_role", RoleManager)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/cash_voucher/12/approve", nil)
		c.Request = c.Request.WithContext(context.Background())

		h.ApproveCashVoucher(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("PostCashVoucher audits 1->2 transition", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectQuery(`SELECT state FROM cash_voucher`).
			WithArgs(12, int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec(`UPDATE cash_voucher SET state = 2`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), "mgr", "manager",
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				"cash_voucher", "12", "post",
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		h := New(sqlDB, db.New(sqlDB), nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "12"}}
		c.Set("decoded_jwt", &model.Claims{Id: 7, Username: "mgr", Role: RoleManager})
		c.Set("user_role", RoleManager)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/cash_voucher/12/post", nil)

		h.PostCashVoucher(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ApproveCashVoucher writes no phantom audit when 0 rows affected", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectQuery(`SELECT state FROM cash_voucher`).
			WithArgs(12, int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec(`UPDATE cash_voucher SET state = 1`).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		h := New(sqlDB, db.New(sqlDB), nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "12"}}
		c.Set("decoded_jwt", &model.Claims{Id: 7, Username: "mgr", Role: RoleManager})
		c.Set("user_role", RoleManager)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/cash_voucher/12/approve", nil)

		h.ApproveCashVoucher(c)
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d; want 409 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("UpdateCashVoucher records old_values inside tx and omits branch_id from new_values", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT state, voucher_type, amount, payment_method`).
			WithArgs(12, int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{
				"state", "voucher_type", "amount", "payment_method",
				"recipient_type", "recipient_name", "store_id", "branch_id",
			}).AddRow(0, "disbursement", "50.00", "cash", "supplier", "Old Co", int32(1), int64(3)))
		mock.ExpectExec(`UPDATE cash_voucher SET`).
			WillReturnResult(sqlmock.NewResult(0, 1))
		noBranchKey := noSecretArg{forbidden: []string{"branch_id"}}
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), "mgr", "manager",
				uint64(3), uint64(1), sqlmock.AnyArg(),
				"cash_voucher", "12", "update",
				noBranchKey, noBranchKey, `["amount","recipient_name"]`,
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		h := New(sqlDB, db.New(sqlDB), nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: "12"}}
		c.Set("decoded_jwt", &model.Claims{Id: 7, Username: "mgr", Role: RoleManager})
		c.Set("user_role", RoleManager)
		body := `{
			"voucher_type": "disbursement",
			"effective_date": "2026-12-03T00:00:00Z",
			"amount": "125.00",
			"recipient_type": "supplier",
			"recipient_name": "New Co",
			"store_id": 1,
			"branch_id": 99
		}`
		c.Request = httptest.NewRequest(http.MethodPut, "/api/v2/cash_voucher/12", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		h.UpdateCashVoucher(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDeletePurchaseBillDetailAuditsStateTransition(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT state FROM purchase_bill WHERE id = \? FOR UPDATE`).
		WithArgs(uint64(88)).
		WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(3))
	mock.ExpectQuery(`SELECT COALESCE\(value, 'disable'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("disable"))
	mock.ExpectExec(`UPDATE purchase_bill SET state = -1, updated_by = \? WHERE id = \?`).
		WithArgs(int32(1), uint64(88)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO audit_logs").
		WithArgs(
			sqlmock.AnyArg(), "admin", "admin",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"purchase_bill", "88", "delete",
			`{"state":3}`, `{"state":-1}`, `["state"]`,
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	h := New(sqlDB, db.New(sqlDB), nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "88"}}
	c.Set("decoded_jwt", &model.Claims{Id: 1, Username: "admin", Role: RoleAdmin})
	c.Set("user_role", RoleAdmin)
	c.Request = httptest.NewRequest(http.MethodDelete, "/api/v2/purchase_bill/88", nil)

	h.DeletePurchaseBillDetail(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", w.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateBranchZatcaConfigRejectsMismatchedBranchID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	h := New(sqlDB, db.New(sqlDB), nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "7"}}
	c.Set("decoded_jwt", &model.Claims{Id: 1, Username: "admin", Role: RoleAdmin})
	c.Set("user_role", RoleAdmin)
	c.Request = httptest.NewRequest(http.MethodPut, "/api/v2/branch/7/zatca", strings.NewReader(`{"branch_id":8,"seller_vat":"300000000000003"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.UpdateBranchZatcaConfig(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400 (body=%s)", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMarkAndUnmarkBillReceivedPreventPhantomAuditOnZeroRows(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name    string
		method  string
		handler func(*handler) gin.HandlerFunc
		sqlPat  string
	}{
		{"MarkBillReceived", http.MethodPut, func(h *handler) gin.HandlerFunc { return h.MarkBillReceived }, `SET received_at = NOW\(\)`},
		{"UnmarkBillReceived", http.MethodDelete, func(h *handler) gin.HandlerFunc { return h.UnmarkBillReceived }, `SET received_at = NULL`},
	} {
		t.Run(tc.name+" returns 404 without audit when 0 rows affected", func(t *testing.T) {
			sqlDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer sqlDB.Close()

			mock.ExpectBegin()
			mock.ExpectExec(tc.sqlPat).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectRollback()

			h := New(sqlDB, db.New(sqlDB), nil)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Params = gin.Params{{Key: "id", Value: "999"}}
			c.Set("decoded_jwt", &model.Claims{Id: 7, Username: "mgr", Role: RoleManager})
			c.Set("user_role", RoleManager)
			c.Request = httptest.NewRequest(tc.method, "/api/v2/purchase_bill/999/received", nil)

			tc.handler(&h)(c)
			if w.Code != http.StatusNotFound {
				t.Fatalf("status = %d; want 404 (body=%s)", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUpdateUserEmptyEmailPhoneDoNotFalselyChangeAuditDiff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM user WHERE id = \?`).
		WithArgs(int32(55)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "username", "full_name", "email", "phone", "role", "is_active", "company_id", "last_login",
			"created_by", "updated_by", "created_at", "updated_at",
		}).AddRow(int32(55), "cashier1", "Old Name", "old@example.com", "0500000000", "employee", true, int32(1), "", nil, nil, now, now))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE user SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO audit_logs").
		WithArgs(
			sqlmock.AnyArg(), "admin", "admin",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"user", "55", "update",
			sqlmock.AnyArg(), sqlmock.AnyArg(), `["full_name"]`,
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	h := New(sqlDB, db.New(sqlDB), nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "55"}}
	c.Set("decoded_jwt", &model.Claims{Id: 1, Username: "admin", Role: RoleAdmin})
	c.Set("user_role", RoleAdmin)
	// Empty phone leaves the DB column unchanged via COALESCE, so only full_name should be in changed_fields.
	c.Request = httptest.NewRequest(http.MethodPut, "/api/v2/user/55", strings.NewReader(`{"full_name":"New Name","phone":""}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.UpdateUser(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
