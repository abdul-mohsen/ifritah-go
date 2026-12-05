package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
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
)

func newWave2Context(t *testing.T, method, path, body string, params gin.Params, userID int64, username, role string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = params
	c.Set("decoded_jwt", &model.Claims{Id: userID, Username: username, Role: role})
	c.Set("user_id", userID)
	c.Set("userId", userID)
	c.Set("username", username)
	c.Set("user_role", role)
	c.Request = c.Request.WithContext(observability.WithActor(c.Request.Context(), userID, username, role))
	return c, w
}

func expectAuditInsert(mock sqlmock.Sqlmock, entityType, entityID, action string) {
	mock.ExpectExec("INSERT INTO audit_logs").
		WithArgs(
			sqlmock.AnyArg(), // actor_user_id
			sqlmock.AnyArg(), // actor_username
			sqlmock.AnyArg(), // actor_role
			sqlmock.AnyArg(), // branch_id
			sqlmock.AnyArg(), // store_id
			sqlmock.AnyArg(), // pos_id
			entityType,       // entity_type
			entityID,         // entity_id
			action,           // action
			sqlmock.AnyArg(), // old_values
			sqlmock.AnyArg(), // new_values
			sqlmock.AnyArg(), // changed_fields
			sqlmock.AnyArg(), // reason
			sqlmock.AnyArg(), // request_id
			sqlmock.AnyArg(), // trace_id
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
}

func TestActorHelpersAndResolveActorNames(t *testing.T) {
	t.Run("actorUserIDPtr handles absent, invalid, overflow, and valid IDs", func(t *testing.T) {
		if got := actorUserIDPtr(context.Background()); got != nil {
			t.Fatalf("empty ctx = %v; want nil", got)
		}
		if got := actorUserIDPtr(observability.WithUserID(context.Background(), -5)); got != nil {
			t.Fatalf("negative uid = %v; want nil", got)
		}
		if got := actorUserIDPtr(observability.WithUserID(context.Background(), math.MaxInt32+1)); got != nil {
			t.Fatalf("overflow uid = %v; want nil", got)
		}
		ctx := observability.WithUserID(context.Background(), 42)
		got := actorUserIDPtr(ctx)
		if got == nil || *got != 42 {
			t.Fatalf("valid uid = %v; want 42", got)
		}
		n := actorNullInt32(ctx)
		if !n.Valid || n.Int32 != 42 {
			t.Fatalf("actorNullInt32 = %+v; want {42 true}", n)
		}
	})

	t.Run("resolveActorNames issues zero queries when both IDs are nil", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		cName, uName := h.resolveActorNames(context.Background(), nil, nil)
		if cName != "" || uName != "" {
			t.Fatalf("got (%q, %q); want empty", cName, uName)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("resolveActorNames deduplicates identical IDs into one 1-arg query", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		id := int32(7)
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?\)`).
			WithArgs(int32(7)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).AddRow(int32(7), "alice"))

		cName, uName := h.resolveActorNames(context.Background(), &id, &id)
		if cName != "alice" || uName != "alice" {
			t.Fatalf("got (%q, %q); want (alice, alice)", cName, uName)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("resolveActorNames resolves two distinct IDs in one query", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		cID, uID := int32(7), int32(9)
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(7), int32(9)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(7), "creator").
				AddRow(int32(9), "editor"))

		cName, uName := h.resolveActorNames(context.Background(), &cID, &uID)
		if cName != "creator" || uName != "editor" {
			t.Fatalf("got (%q, %q); want (creator, editor)", cName, uName)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDetailEndpointsExposeActorMetadata(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("GetProduct exposes created_by/updated_by and names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`select .* from product p where p\.id = \?`).
			WithArgs(uint64(10)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "article_id", "store_id", "status", "shelf_number", "min_stock",
				"cost_price", "price", "quantity", "is_deleted", "name",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(uint64(10), nil, int32(1), int32(0), "A1", int32(5), "10.00", "20.00", "5.000", false, "Filter", int32(3), int32(8), now, now))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(3), int32(8)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(3), "alice").
				AddRow(int32(8), "bob"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/product/10", "", gin.Params{{Key: "id", Value: "10"}}, 8, "bob", RoleAdmin)
		h.GetProduct(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(3) || body["updated_by"] != float64(8) ||
			body["created_by_name"] != "alice" || body["updated_by_name"] != "bob" ||
			body["created_at"] == nil || body["updated_at"] == nil {
			t.Fatalf("unexpected actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetCashVoucher exposes updated_by and actor names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM cash_voucher`).
			WithArgs(5, int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "voucher_number", "voucher_type", "effective_date", "amount",
				"payment_method", "state", "reference_type", "reference_id",
				"recipient_type", "recipient_id", "recipient_name",
				"description", "note", "bank_name", "bank_account", "transaction_reference",
				"store_id", "merchant_id", "branch_id",
				"created_by", "updated_by", "approved_by", "approved_at", "created_at", "updated_at",
			}).AddRow(
				5, 1, "disbursement", now, "100.00",
				"cash", 0, nil, nil,
				"supplier", nil, "Acme",
				nil, nil, nil, nil, nil,
				1, 7, 2,
				7, int32(9), nil, nil, now, now,
			))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(7), int32(9)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(7), "creator").
				AddRow(int32(9), "editor"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/cash_voucher/5", "", gin.Params{{Key: "id", Value: "5"}}, 7, "creator", RoleManager)
		h.GetCashVoucher(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(7) || body["updated_by"] != float64(9) ||
			body["created_by_name"] != "creator" || body["updated_by_name"] != "editor" {
			t.Fatalf("unexpected actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetCompany exposes updated_by, updated_by_name, updated_at", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectQuery(`FROM company WHERE id = \?`).
			WithArgs(int32(1)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "name", "name_ar", "vat_registration_number",
				"commercial_registration_number", "business_category",
				"updated_by", "updated_at",
			}).AddRow(int32(1), "Acme", "أكمي", "300000000000003", "1010101010", "Supply activities", int32(4), now))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?\)`).
			WithArgs(int32(4)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).AddRow(int32(4), "ceo"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/company", "", nil, 1, "admin", RoleAdmin)
		h.GetCompany(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["updated_by"] != float64(4) || body["updated_by_name"] != "ceo" || body["updated_at"] == nil {
			t.Fatalf("unexpected company actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetBranch exposes created_by, updated_by, actor names, updated_at", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM branches WHERE id = \?`).
			WithArgs(3).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "name", "address", "city", "phone", "company_id", "manager_id", "is_active",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(3, "Riyadh", "Street 1", "Riyadh", "0550000000", 1, nil, true, int32(1), int32(2), "2026-12-01T00:00:00Z", "2026-12-05T12:00:00Z"))
		mock.ExpectQuery(`SELECT id, name FROM store WHERE branch_id = \?`).
			WithArgs(3).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name"}))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(1), int32(2)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(1), "admin1").
				AddRow(int32(2), "admin2"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/branch/3", "", gin.Params{{Key: "id", Value: "3"}}, 1, "admin1", RoleAdmin)
		h.GetBranch(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body struct {
			Detail map[string]any `json:"detail"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Detail["created_by"] != float64(1) || body.Detail["updated_by"] != float64(2) ||
			body.Detail["created_by_name"] != "admin1" || body.Detail["updated_by_name"] != "admin2" ||
			body.Detail["updated_at"] != "2026-12-05T12:00:00Z" {
			t.Fatalf("unexpected branch detail: %+v", body.Detail)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetStore exposes created_by, updated_by, and actor names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM store s`).
			WithArgs(4).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "name", "status", "company_id", "branch_id", "branch_name", "address_name",
				"building_number", "street_name", "district", "city", "region", "postal_code",
				"additional_number", "unit_number", "country",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(4, "Main Store", "0", 1, 2, "Riyadh", "", "", "", "", "", "", "", "", "", "SA", int32(5), int32(5), "2026-12-01", "2026-12-05"))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?\)`).
			WithArgs(int32(5)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).AddRow(int32(5), "ops"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/store/4", "", gin.Params{{Key: "id", Value: "4"}}, 5, "ops", RoleAdmin)
		h.GetStore(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body struct {
			Detail map[string]any `json:"detail"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Detail["created_by"] != float64(5) || body.Detail["updated_by"] != float64(5) ||
			body.Detail["created_by_name"] != "ops" || body.Detail["updated_by_name"] != "ops" {
			t.Fatalf("unexpected store detail: %+v", body.Detail)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetOrder exposes created_by, updated_by, and actor names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM orders o`).
			WithArgs(uint32(11)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "sequence_number", "client_id", "customer_name", "store_id", "status", "total", "note",
				"created_by", "updated_by", "created_at", "updated_at", "client_name", "store_name",
			}).AddRow(uint32(11), "ORD-011", nil, "Walk-in", int32(1), "pending", "50.00", "", int32(6), int32(8), "2026-12-01T00:00:00", "2026-12-05T12:00:00", "Walk-in", "Main"))
		mock.ExpectQuery(`FROM order_items`).
			WithArgs(uint32(11)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "part_id", "part_name", "quantity", "unit_price", "line_total"}))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(6), int32(8)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(6), "sales1").
				AddRow(int32(8), "mgr1"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/order/11", "", gin.Params{{Key: "id", Value: "11"}}, 8, "mgr1", RoleManager)
		h.GetOrder(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body struct {
			Detail map[string]any `json:"detail"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Detail["created_by"] != float64(6) || body.Detail["updated_by"] != float64(8) ||
			body.Detail["created_by_name"] != "sales1" || body.Detail["updated_by_name"] != "mgr1" {
			t.Fatalf("unexpected order detail: %+v", body.Detail)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetUserByID exposes created_by, updated_by, actor names, timestamps", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM user WHERE id = \?`).
			WithArgs(int32(20)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "username", "full_name", "email", "phone", "role", "is_active", "company_id", "last_login",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(int32(20), "emp1", "Emp One", "e@example.com", "0550000001", "employee", true, int32(1), "", int32(1), int32(2), now, now))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(1), int32(2)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(1), "root").
				AddRow(int32(2), "hr"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/user/20", "", gin.Params{{Key: "id", Value: "20"}}, 1, "root", RoleAdmin)
		h.GetUserByID(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data["created_by"] != float64(1) || body.Data["updated_by"] != float64(2) ||
			body.Data["created_by_name"] != "root" || body.Data["updated_by_name"] != "hr" ||
			body.Data["created_at"] == nil || body.Data["updated_at"] == nil {
			t.Fatalf("unexpected user data: %+v", body.Data)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetBillDetail exposes created_by, updated_by, actor names, timestamps", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		expectScopeStoreIDs(mock, RoleAdmin, 1)
		seqStr := "42"
		mock.ExpectQuery(getBillPDFPattern).
			WithArgs(uint64(42), int32(1), nil, nil).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "effective_date", "payment_due_date", "state", "discount", "store_id", "sequence_number",
				"merchant_id", "maintenance_cost", "note", "username", "client_id", "user_phone_number", "qr_code",
				"invoice_uuid", "invoice_hash", "branch_id", "payment_method", "deliver_date",
				"total_before_vat", "total_vat", "total", "discount_amount", "amount_paid", "sequence_number_str",
				"pos_id", "bill_request_id", "request_fingerprint", "request_fingerprint_version",
				"created_by", "updated_by", "created_at", "updated_at",
				"company_name", "vat_registration_number", "commercial_registration_number", "address_name", "store_name",
				"credit_state", "credit_note", "credit_id",
			}).AddRow(
				uint64(42), now, nil, int32(1), "0.00", int32(1), uint64(42),
				int32(7), "0.00", nil, nil, nil, nil, nil,
				sql.NullString{}, nil, nil, int32(10), nil,
				"100.00", "15.00", "115.00", "0.00", "115.00", &seqStr,
				nil, nil, nil, int64(1),
				int32(7), int32(9), now, now,
				"Ifritah", nil, nil, nil, "Main Store",
				nil, nil, uint64(91),
			))
		mock.ExpectQuery(getBillProductsPattern).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "product_id", "bill_id", "vat", "price", "quantity", "name", "part_name", "type", "discount",
				"total_before_discount", "total_before_vat", "vat_total", "total_including_vat",
			}))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(7), int32(9)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(7), "cashier").
				AddRow(int32(9), "supervisor"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/bill/42", "", gin.Params{{Key: "id", Value: "42"}}, 7, "cashier", RoleAdmin)
		h.GetBillDetail(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(7) || body["updated_by"] != float64(9) ||
			body["created_by_name"] != "cashier" || body["updated_by_name"] != "supervisor" ||
			body["created_at"] == nil || body["updated_at"] == nil ||
			body["credit_note_id"] != float64(91) {
			t.Fatalf("unexpected bill actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetPurchaseBillDetail exposes created_by, updated_by, actor names, timestamps", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`from purchase_bill as b`).
			WithArgs(int32(7), uint64(50)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "effective_date", "payment_due_date", "state", "discount", "supplier_id",
				"sequence_number", "supplier_sequence_number", "vat_sequence_number",
				"store_id", "merchant_id", "pdf_link", "payment_method", "deliver_date",
				"received_at", "received_by", "total_before_vat", "total_vat", "total", "amount_paid",
				"sequence_number_str", "supplier_sequence_number_str",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(
				uint64(50), now, nil, int32(3), "0", int32(5),
				uint64(1), uint64(100), nil,
				int32(1), int32(7), nil, int32(10), nil,
				nil, nil, "100.00", "15.00", "115.00", "0.00",
				nil, nil,
				int32(7), int32(11), now, now,
			))
		mock.ExpectQuery(`from purchase_bill_product`).
			WithArgs(uint64(50)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "product_id", "bill_id", "vat", "price", "cost_price", "shelf_number",
				"quantity", "name", "type", "total_before_vat", "vat_total", "total_including_vat",
			}))
		mock.ExpectQuery(`from purchase_bill_attachments`).
			WithArgs(uint64(50)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "purchase_bill_id", "file_key", "created_at"}))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(7), int32(11)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(7), "buyer").
				AddRow(int32(11), "auditor"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/purchase_bill/50", "", gin.Params{{Key: "id", Value: "50"}}, 7, "buyer", RoleAdmin)
		h.GetPurchaseBillDetail(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(7) || body["updated_by"] != float64(11) ||
			body["created_by_name"] != "buyer" || body["updated_by_name"] != "auditor" ||
			body["created_at"] == nil || body["updated_at"] == nil {
			t.Fatalf("unexpected purchase bill actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetClient exposes created_by, updated_by, actor names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM client WHERE id = \?`).
			WithArgs(uint32(12)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "name", "number", "company_name", "email", "phone", "address", "short_address",
				"street", "building", "district", "city", "postal_code", "country", "scheme_id", "registration_id",
				"created_at", "updated_at", "vat_number", "commercial_registration", "is_deleted",
				"bank_account", "preferred_payment_method", "credit_limit", "payment_terms_days",
				"created_by", "updated_by",
			}).AddRow(
				uint32(12), "Ali", nil, "Ali Co", "ali@example.com", "0550000000", "Riyadh", nil,
				nil, nil, nil, nil, nil, "SA", nil, nil,
				now, now, "300000000000003", nil, false,
				nil, int8(10), "0.00", int32(0),
				int32(3), int32(4),
			))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(3), int32(4)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(3), "alice").
				AddRow(int32(4), "bob"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/client/12", "", gin.Params{{Key: "id", Value: "12"}}, 3, "alice", RoleAdmin)
		h.GetClient(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(3) || body["updated_by"] != float64(4) ||
			body["created_by_name"] != "alice" || body["updated_by_name"] != "bob" {
			t.Fatalf("unexpected client actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetSupplier exposes created_by, updated_by, actor names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT company_id FROM user where id = \?`).
			WithArgs(int32(3)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(int32(1)))
		mock.ExpectQuery(`From supplier where is_deleted`).
			WithArgs(int64(19)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "company_id", "name", "address", "short_address", "phone_number",
				"number", "vat_number", "commercial_registration", "is_deleted", "bank_account",
				"created_at", "updated_at", "is_postpaid", "credit_limit", "payment_terms_days",
				"preferred_payment_method", "email", "created_by", "updated_by",
			}).AddRow(
				int64(19), int32(1), "Parts", nil, nil, nil,
				nil, nil, nil, false, nil,
				now, now, false, "0.00", int32(0),
				int32(10), nil, int32(3), int32(5),
			))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(3), int32(5)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(3), "alice").
				AddRow(int32(5), "carol"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/supplier/19", "", gin.Params{{Key: "id", Value: "19"}}, 3, "alice", RoleAdmin)
		h.GetSupplier(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(3) || body["updated_by"] != float64(5) ||
			body["created_by_name"] != "alice" || body["updated_by_name"] != "carol" {
			t.Fatalf("unexpected supplier actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetBranchZatcaConfig exposes created_by, updated_by, actor names, timestamps", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`FROM branch_zatca_config as config`).
			WithArgs(uint32(7)).
			WillReturnRows(sqlmock.NewRows([]string{
				"orgID", "orgUnit", "orgName", "csrCountry", "csrLoc", "bizCat",
				"vat", "crn", "street", "building", "district", "postal",
				"csrLen", "prodLen", "zatca_registered_at", "zatca_status", "zatca_onboarded_at",
				"onboard_state", "last_error",
				"name", "created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(
				"300000000000003", "Riyadh", "Acme", "SA", "Riyadh", "Supply activities",
				"300000000000003", "1010101010", "King Rd", "1", "Olaya", "12345",
				int32(0), int32(0), nil, int8(3), nil,
				"not_started", "",
				"Branch 7", int32(1), int32(2), now, now,
			))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(1), int32(2)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(1), "admin1").
				AddRow(int32(2), "admin2"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/branch/7/zatca", "", gin.Params{{Key: "id", Value: "7"}}, 1, "admin1", RoleAdmin)
		h.GetBranchZatcaConfig(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["created_by"] != float64(1) || body["updated_by"] != float64(2) ||
			body["created_by_name"] != "admin1" || body["updated_by_name"] != "admin2" ||
			body["created_at"] == nil || body["updated_at"] == nil {
			t.Fatalf("unexpected zatca config actor fields: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestWave2MutationHandlersAuditAndActorColumns(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("UpdateCompany sets updated_by and audits diff in transaction", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM company WHERE id = \?`).
			WithArgs(int32(1)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "name", "name_ar", "vat_registration_number",
				"commercial_registration_number", "business_category",
				"updated_by", "updated_at",
			}).AddRow(int32(1), "OldCo", "قديم", "300000000000003", "1010101010", "Supply activities", nil, now))
		mock.ExpectExec(`UPDATE company\s+SET name = \?, name_ar = \?, updated_by = \?\s+WHERE id = \?`).
			WithArgs("NewCo", "جديد", int32(7), int32(1)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "company", "1", "update")
		mock.ExpectCommit()

		c, w := newWave2Context(t, http.MethodPut, "/api/v2/company", `{"name":"NewCo","name_ar":"جديد"}`, nil, 7, "admin", RoleAdmin)
		h.UpdateCompany(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("UpdateCompany rolls back when audit insert fails", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM company WHERE id = \?`).
			WithArgs(int32(1)).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`UPDATE company`).
			WithArgs("NewCo", "جديد", int32(7), int32(1)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").WillReturnError(errors.New("audit failure"))
		mock.ExpectRollback()

		c, w := newWave2Context(t, http.MethodPut, "/api/v2/company", `{"name":"NewCo","name_ar":"جديد"}`, nil, 7, "admin", RoleAdmin)
		h.UpdateCompany(c)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d; want 500 (body=%s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("UpdateProduct and DeleteProduct set updated_by and audit in transaction", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectBegin()
		mock.ExpectQuery(`select .* from product p where p\.id = \?`).
			WithArgs(uint64(15)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "article_id", "store_id", "status", "shelf_number", "min_stock",
				"cost_price", "price", "quantity", "is_deleted", "name",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(uint64(15), nil, int32(2), int32(0), "A1", int32(5), "10.00", "20.00", "5.000", false, "Pad", nil, nil, now, now))
		mock.ExpectExec(`update product\s+set price = \?, cost_price = \?, shelf_number = \?, quantity = \?, updated_by = \? where id = \? and is_deleted = FALSE`).
			WithArgs("25", "12", "B2", "8", int32(7), uint64(15)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO audit_logs").
			WithArgs(
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
				sqlmock.AnyArg(), uint64(2), sqlmock.AnyArg(),
				"product", "15", "update",
				`{"cost_price":"10.00","price":"20.00","quantity":"5.000","shelf_number":"A1"}`,
				`{"cost_price":"12.00","price":"25.00","quantity":"8.000","shelf_number":"B2"}`,
				`["cost_price","price","quantity","shelf_number"]`,
				sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		c, w := newWave2Context(t, http.MethodPut, "/api/v2/product/15", `{"price":"25","cost_price":"12","shelf_number":"B2","quantity":"8"}`, gin.Params{{Key: "id", Value: "15"}}, 7, "mgr", RoleManager)
		h.UpdateProduct(c)
		if w.Code != http.StatusOK {
			t.Fatalf("UpdateProduct status = %d; want 200", w.Code)
		}

		mock.ExpectBegin()
		mock.ExpectExec(`update product set is_deleted = TRUE, updated_by = \? where id = \? and is_deleted = FALSE`).
			WithArgs(int32(7), uint64(15)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "product", "15", "delete")
		mock.ExpectCommit()

		c2, w2 := newWave2Context(t, http.MethodDelete, "/api/v2/product/15", "", gin.Params{{Key: "id", Value: "15"}}, 7, "mgr", RoleManager)
		h.DeleteProduct(c2)
		if w2.Code != http.StatusOK {
			t.Fatalf("DeleteProduct status = %d; want 200", w2.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CreateClient, UpdateClient, DeleteClient set actor columns and audit", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		clientBody := `{"name":"Ali","company_name":"Ali Co","email":"ali@example.com","phone":"0551111111","address":"Riyadh","vat_number":"300000000000003"}`

		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO client`).
			WithArgs("Ali", "Ali Co", "ali@example.com", "0551111111", "Riyadh", "300000000000003", nil, nil, int8(0), "0", int32(0), nil, nil, int32(7), int32(7)).
			WillReturnResult(sqlmock.NewResult(33, 1))
		expectAuditInsert(mock, "client", "33", "create")
		mock.ExpectCommit()

		c, w := newWave2Context(t, http.MethodPost, "/api/v2/client", clientBody, nil, 7, "emp", RoleEmployee)
		h.CreateClient(c)
		c.Writer.WriteHeaderNow()
		if w.Code != http.StatusCreated {
			t.Fatalf("CreateClient status = %d; want 201", w.Code)
		}

		mock.ExpectBegin()
		mock.ExpectQuery(`FROM client WHERE id = \?`).
			WithArgs(uint32(33)).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`UPDATE client set`).
			WithArgs("Ali", "Ali Co", "ali@example.com", "0551111111", "Riyadh", "300000000000003", nil, nil, int8(0), "0", int32(0), nil, nil, int32(7), uint32(33)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "client", "33", "update")
		mock.ExpectCommit()

		c2, w2 := newWave2Context(t, http.MethodPut, "/api/v2/client/33", clientBody, gin.Params{{Key: "id", Value: "33"}}, 7, "emp", RoleEmployee)
		h.UpdateClient(c2)
		c2.Writer.WriteHeaderNow()
		if w2.Code != http.StatusCreated {
			t.Fatalf("UpdateClient status = %d; want 201", w2.Code)
		}

		mock.ExpectBegin()
		mock.ExpectExec(`update client set is_deleted = TRUE, updated_by = \? where id = \? and is_deleted = FALSE`).
			WithArgs(int32(7), uint32(33)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "client", "33", "delete")
		mock.ExpectCommit()

		c3, w3 := newWave2Context(t, http.MethodDelete, "/api/v2/client/33", "", gin.Params{{Key: "id", Value: "33"}}, 7, "mgr", RoleManager)
		h.DeleteClient(c3)
		c3.Writer.WriteHeaderNow()
		if w3.Code != http.StatusOK {
			t.Fatalf("DeleteClient status = %d; want 200", w3.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("AddSupplier, EditSupplier (nil credit_limit), DeleteSupplier set actor columns and audit", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectQuery(`SELECT company_id FROM user where id = \?;`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO supplier`).
			WithArgs(int32(1), "Parts Co", nil, nil, nil, nil, nil, false, "0", int32(0), int32(0), nil, nil, nil, int32(7), int32(7)).
			WillReturnResult(sqlmock.NewResult(44, 1))
		expectAuditInsert(mock, "supplier", "44", "create")
		mock.ExpectCommit()

		c, w := newWave2Context(t, http.MethodPost, "/api/v2/supplier", `{"name":"Parts Co"}`, nil, 7, "emp", RoleEmployee)
		h.AddSupplier(c)
		if w.Code != http.StatusCreated {
			t.Fatalf("AddSupplier status = %d; want 201 (body=%s)", w.Code, w.Body.String())
		}

		mock.ExpectQuery(`SELECT company_id FROM user where id = \?;`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectQuery(`From supplier where is_deleted`).
			WithArgs(int64(44)).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`UPDATE supplier SET`).
			WithArgs("Parts Co 2", nil, nil, nil, nil, nil, false, "0", int32(0), int32(0), nil, nil, nil, int32(7), int64(44)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "supplier", "44", "update")
		mock.ExpectCommit()

		c2, w2 := newWave2Context(t, http.MethodPut, "/api/v2/supplier/44", `{"name":"Parts Co 2"}`, gin.Params{{Key: "id", Value: "44"}}, 7, "mgr", RoleManager)
		h.EditSupplier(c2)
		if w2.Code != http.StatusOK {
			t.Fatalf("EditSupplier status = %d; want 200", w2.Code)
		}

		mock.ExpectQuery(`SELECT company_id FROM user where id = \?;`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec(`UPDATE supplier SET is_deleted=TRUE, updated_by=\? WHERE company_id=\? AND id=\? AND is_deleted=FALSE;`).
			WithArgs(int32(7), 1, int64(44)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "supplier", "44", "delete")
		mock.ExpectCommit()

		c3, w3 := newWave2Context(t, http.MethodDelete, "/api/v2/supplier/44", "", gin.Params{{Key: "id", Value: "44"}}, 7, "mgr", RoleManager)
		h.DeleteSupplier(c3)
		c3.Writer.WriteHeaderNow()
		if w3.Code != http.StatusNoContent {
			t.Fatalf("DeleteSupplier status = %d; want 204", w3.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("DeleteSupplier validates id and returns 500 on DB error", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		cBad, wBad := newWave2Context(t, http.MethodDelete, "/api/v2/supplier/abc", "", gin.Params{{Key: "id", Value: "abc"}}, 7, "mgr", RoleManager)
		h.DeleteSupplier(cBad)
		if wBad.Code != http.StatusBadRequest {
			t.Fatalf("DeleteSupplier(invalid id) status = %d; want 400", wBad.Code)
		}

		mock.ExpectQuery(`SELECT company_id FROM user where id = \?;`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec(`UPDATE supplier SET is_deleted=TRUE, updated_by=\? WHERE company_id=\? AND id=\? AND is_deleted=FALSE;`).
			WithArgs(int32(7), 1, int64(44)).
			WillReturnError(errors.New("db write failed"))
		mock.ExpectRollback()

		cErr, wErr := newWave2Context(t, http.MethodDelete, "/api/v2/supplier/44", "", gin.Params{{Key: "id", Value: "44"}}, 7, "mgr", RoleManager)
		h.DeleteSupplier(cErr)
		cErr.Writer.WriteHeaderNow()
		if wErr.Code != http.StatusInternalServerError {
			t.Fatalf("DeleteSupplier(db error) status = %d; want 500", wErr.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("UpdateUser returns 404 when missing and 200 without audit on idempotent no-op", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		// Missing user -> 404 without opening tx or auditing.
		mock.ExpectQuery(`FROM user WHERE id = \?`).
			WithArgs(int32(999)).
			WillReturnError(sql.ErrNoRows)

		cMissing, wMissing := newWave2Context(t, http.MethodPut, "/api/v2/user/999", `{"full_name":"Same"}`, gin.Params{{Key: "id", Value: "999"}}, 1, "admin", RoleAdmin)
		h.UpdateUser(cMissing)
		if wMissing.Code != http.StatusNotFound {
			t.Fatalf("UpdateUser(missing) status = %d; want 404", wMissing.Code)
		}

		// Existing user with 0 rows affected (identical PUT) -> 200 OK, commit, no phantom audit.
		mock.ExpectQuery(`FROM user WHERE id = \?`).
			WithArgs(int32(55)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "username", "full_name", "email", "phone", "role", "is_active", "company_id", "last_login",
				"created_by", "updated_by", "created_at", "updated_at",
			}).AddRow(int32(55), "cashier1", "Same Name", "a@example.com", "0500000000", "employee", true, int32(1), "", nil, nil, now, now))
		mock.ExpectBegin()
		mock.ExpectExec(`UPDATE user SET`).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()

		cNoOp, wNoOp := newWave2Context(t, http.MethodPut, "/api/v2/user/55", `{"full_name":"Same Name"}`, gin.Params{{Key: "id", Value: "55"}}, 1, "admin", RoleAdmin)
		h.UpdateUser(cNoOp)
		if wNoOp.Code != http.StatusOK {
			t.Fatalf("UpdateUser(idempotent) status = %d; want 200 (body=%s)", wNoOp.Code, wNoOp.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("GetBillCreditDetail exposes credit_note_id and actor names", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		expectScopeStoreIDs(mock, RoleAdmin, 1)
		mock.ExpectQuery(`CONCAT\('https://ifritah\.com/bill/'`).
			WithArgs(uint64(42), int32(1), nil, nil).
			WillReturnRows(sqlmock.NewRows([]string{
				"url", "effective_date", "payment_due_date", "state", "discount", "store_id",
				"sequence_number", "merchant_id", "maintenance_cost", "note", "userName",
				"user_phone_number", "company_name", "vat_registration_number", "address_name",
				"credit_note_id", "credit_state", "credit_note", "created_by", "updated_by", "created_at", "products",
			}).AddRow(
				"https://ifritah.com/bill/42", now, nil, int32(1), "0.00", int32(1),
				uint64(42), int32(7), "0.00", nil, nil,
				nil, "Ifritah", nil, nil,
				uint64(88), int32(1), "damaged", int32(7), int32(9), now, []byte(`[]`),
			))
		mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
			WithArgs(int32(7), int32(9)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
				AddRow(int32(7), "cashier").
				AddRow(int32(9), "mgr"))

		c, w := newWave2Context(t, http.MethodGet, "/api/v2/credit_bill/42", "", gin.Params{{Key: "id", Value: "42"}}, 7, "cashier", RoleAdmin)
		h.GetBillCreditDetail(c)
		if w.Code != http.StatusOK {
			t.Fatalf("GetBillCreditDetail status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["credit_note_id"] != float64(88) || body["created_by"] != float64(7) ||
			body["updated_by"] != float64(9) || body["created_by_name"] != "cashier" ||
			body["updated_by_name"] != "mgr" {
			t.Fatalf("unexpected credit bill detail: %+v", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CreateBranch, UpdateBranch, DeleteBranch set actor columns and prevent phantom audit on 0 rows", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO branches .* created_by, updated_by`).
			WithArgs("Jeddah", "King Rd", "Jeddah", "0550000002", 1, nil, true, int32(1), int32(1)).
			WillReturnResult(sqlmock.NewResult(9, 1))
		expectAuditInsert(mock, "branch", "9", "create")
		mock.ExpectCommit()

		c, w := newWave2Context(t, http.MethodPost, "/api/v2/branch", `{"name":"Jeddah","address":"King Rd","city":"Jeddah","phone":"0550000002"}`, nil, 1, "admin", RoleAdmin)
		h.CreateBranch(c)
		if w.Code != http.StatusCreated {
			t.Fatalf("CreateBranch status = %d; want 201 (body=%s)", w.Code, w.Body.String())
		}

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM branches WHERE id = \?`).
			WithArgs(9).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`UPDATE branches SET .* updated_by=\?`).
			WithArgs("Jeddah North", "King Rd", "Jeddah", "0550000002", 1, nil, true, int32(1), 9).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "branch", "9", "update")
		mock.ExpectCommit()

		c2, w2 := newWave2Context(t, http.MethodPut, "/api/v2/branch/9", `{"name":"Jeddah North","address":"King Rd","city":"Jeddah","phone":"0550000002"}`, gin.Params{{Key: "id", Value: "9"}}, 1, "admin", RoleAdmin)
		h.UpdateBranch(c2)
		if w2.Code != http.StatusOK {
			t.Fatalf("UpdateBranch status = %d; want 200", w2.Code)
		}

		// DeleteBranch with 0 affected rows returns 404 and skips audit_logs.
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM store WHERE branch_id = \?`).
			WithArgs(99).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec(`DELETE FROM branches WHERE id = \?`).
			WithArgs(99).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectRollback()

		c3, w3 := newWave2Context(t, http.MethodDelete, "/api/v2/branch/99", "", gin.Params{{Key: "id", Value: "99"}}, 1, "admin", RoleAdmin)
		h.DeleteBranch(c3)
		if w3.Code != http.StatusNotFound {
			t.Fatalf("DeleteBranch(missing) status = %d; want 404", w3.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CreateStore, UpdateStore, DeleteStore set actor columns and audit", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO store .* created_by, updated_by`).
			WithArgs("Warehouse A", 1, nil, "", "", "", "", "", "", "", "", "", "SA", int32(1), int32(1)).
			WillReturnResult(sqlmock.NewResult(12, 1))
		expectAuditInsert(mock, "store", "12", "create")
		mock.ExpectCommit()

		c, w := newWave2Context(t, http.MethodPost, "/api/v2/store", `{"name":"Warehouse A"}`, nil, 1, "admin", RoleAdmin)
		h.CreateStore(c)
		if w.Code != http.StatusCreated {
			t.Fatalf("CreateStore status = %d; want 201 (body=%s)", w.Code, w.Body.String())
		}

		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM store WHERE id = \?`).
			WithArgs(12).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`UPDATE store SET .* updated_by=\?`).
			WithArgs("Warehouse B", 1, nil, "", "", "", "", "", "", "", "", "", "SA", int32(1), 12).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "store", "12", "update")
		mock.ExpectCommit()

		c2, w2 := newWave2Context(t, http.MethodPut, "/api/v2/store/12", `{"name":"Warehouse B"}`, gin.Params{{Key: "id", Value: "12"}}, 1, "admin", RoleAdmin)
		h.UpdateStore(c2)
		if w2.Code != http.StatusOK {
			t.Fatalf("UpdateStore status = %d; want 200", w2.Code)
		}

		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM bill WHERE store_id = \?`).
			WithArgs(12).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM product WHERE store_id = \? AND is_deleted = 0`).
			WithArgs(12).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec(`DELETE FROM store WHERE id = \?`).
			WithArgs(12).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "store", "12", "delete")
		mock.ExpectCommit()

		c3, w3 := newWave2Context(t, http.MethodDelete, "/api/v2/store/12", "", gin.Params{{Key: "id", Value: "12"}}, 1, "admin", RoleAdmin)
		h.DeleteStore(c3)
		if w3.Code != http.StatusOK {
			t.Fatalf("DeleteStore status = %d; want 200", w3.Code)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CreateOrder, UpdateOrder, DeleteOrder set updated_by and audit in transaction", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		h := New(sqlDB, db.New(sqlDB), nil)

		// CreateOrder
		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM orders WHERE sequence_number = \?`).
			WithArgs("ORD-100").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectExec(`INSERT INTO orders .* created_by, updated_by`).
			WithArgs("ORD-100", nil, "Walk-in", nil, db.OrdersStatusPending, "100", nil, int32(7), int32(7)).
			WillReturnResult(sqlmock.NewResult(21, 1))
		mock.ExpectExec(`INSERT INTO order_items`).
			WithArgs(uint32(21), nil, "Brake Pad", "2", "50", "100").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectAuditInsert(mock, "order", "21", "create")
		mock.ExpectCommit()

		createBody := `{"sequence_number":"ORD-100","customer_name":"Walk-in","items":[{"part_name":"Brake Pad","quantity":2,"unit_price":50}]}`
		c, w := newWave2Context(t, http.MethodPost, "/api/v2/order", createBody, nil, 7, "sales", RoleEmployee)
		h.CreateOrder(c)
		if w.Code != http.StatusCreated {
			t.Fatalf("CreateOrder status = %d; want 201 (body=%s)", w.Code, w.Body.String())
		}

		// UpdateOrder
		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectQuery(`SELECT o\.id FROM orders o`).
			WithArgs(uint32(21), int32(1)).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint32(21)))
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM orders WHERE sequence_number = \? AND id != \?`).
			WithArgs("ORD-100", uint32(21)).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM orders o`).
			WithArgs(uint32(21)).
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec(`UPDATE orders SET .* updated_by = \?`).
			WithArgs("ORD-100", nil, "Walk-in Updated", nil, db.OrdersStatusCompleted, "0", nil, int32(7), uint32(21)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`DELETE FROM order_items WHERE order_id = \?`).
			WithArgs(uint32(21)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "order", "21", "update")
		mock.ExpectCommit()

		updateBody := `{"sequence_number":"ORD-100","customer_name":"Walk-in Updated","status":"completed","items":[]}`
		c2, w2 := newWave2Context(t, http.MethodPut, "/api/v2/order/21", updateBody, gin.Params{{Key: "id", Value: "21"}}, 7, "sales", RoleEmployee)
		h.UpdateOrder(c2)
		if w2.Code != http.StatusOK {
			t.Fatalf("UpdateOrder status = %d; want 200 (body=%s)", w2.Code, w2.Body.String())
		}

		// DeleteOrder
		mock.ExpectQuery(`SELECT COALESCE\(company_id,1\) FROM user WHERE id = \?`).
			WithArgs(int64(7)).
			WillReturnRows(sqlmock.NewRows([]string{"company_id"}).AddRow(1))
		mock.ExpectQuery(`SELECT o\.id FROM orders o`).
			WithArgs(uint32(21), int32(1)).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint32(21)))
		mock.ExpectBegin()
		mock.ExpectExec(`DELETE FROM orders WHERE id = \?`).
			WithArgs(uint32(21)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		expectAuditInsert(mock, "order", "21", "delete")
		mock.ExpectCommit()

		c3, w3 := newWave2Context(t, http.MethodDelete, "/api/v2/order/21", "", gin.Params{{Key: "id", Value: "21"}}, 7, "mgr", RoleManager)
		h.DeleteOrder(c3)
		if w3.Code != http.StatusOK {
			t.Fatalf("DeleteOrder status = %d; want 200 (body=%s)", w3.Code, w3.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("recordCreditNoteAudit writes credit_note audit entry in transaction", func(t *testing.T) {
		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectBegin()
		expectAuditInsert(mock, "credit_note", "77", "create")
		mock.ExpectCommit()

		ctx := observability.WithActor(context.Background(), 7, "mgr", RoleManager)
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := recordCreditNoteAudit(ctx, tx, 77, 42, "damaged item"); err != nil {
			t.Fatalf("recordCreditNoteAudit: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
