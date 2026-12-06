package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/nats-io/nats.go"
)

func zatcaBranchConfigColumns() []string {
	return []string{
		"orgID", "orgUnit", "orgName", "csrCountry", "csrLoc", "bizCat",
		"vat", "crn", "street", "building", "district", "postal",
		"csrLen", "prodLen", "zatca_registered_at", "zatca_status", "zatca_onboarded_at",
		"onboard_state", "last_error",
		"name", "created_by", "updated_by", "created_at", "updated_at",
	}
}

func TestGetBranchZatcaConfigReturnsOnboardStateAndLastError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	onboardedAt := now.Add(-10 * time.Minute)

	cases := []struct {
		name           string
		zatcaStatus    int8
		onboardState   string
		lastError      string
		csrLen         int32
		prodLen        int32
		registeredAt   any
		onboardedAtVal any
	}{
		{
			name:         "not_started",
			zatcaStatus:  ZatcaStatusNotActive,
			onboardState: "not_started",
			lastError:    "",
		},
		{
			name:         "csr in progress",
			zatcaStatus:  ZatcaStatusNotActive,
			onboardState: "csr",
			lastError:    "",
			csrLen:       128,
		},
		{
			name:         "failed with last_error",
			zatcaStatus:  ZatcaStatusNotActive,
			onboardState: "failed",
			lastError:    "ZATCA compliance CSID failed: invalid OTP",
			csrLen:       128,
		},
		{
			name:           "done with active status",
			zatcaStatus:    ZatcaStatusActive,
			onboardState:   "done",
			lastError:      "",
			csrLen:         512,
			prodLen:        64,
			registeredAt:   onboardedAt,
			onboardedAtVal: onboardedAt,
		},
	}

	requiredKeys := []string{
		"orgid", "orgunit", "orgname", "csrcountry", "csrloc", "bizcat",
		"vat", "crn", "street", "building", "district", "postal",
		"csrlen", "prodlen", "zatca_registered_at", "zatca_status", "zatca_onboarded_at",
		"onboard_state", "last_error", "name",
		"created_by", "updated_by", "created_at", "updated_at",
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer sqlDB.Close()

			mock.ExpectQuery(`COALESCE\(onboard_state,\s*'not_started'\)\s+as\s+onboard_state,\s*COALESCE\(last_error,\s*''\)\s+as\s+last_error`).
				WithArgs(uint32(7)).
				WillReturnRows(sqlmock.NewRows(zatcaBranchConfigColumns()).AddRow(
					"300000000000003", "Riyadh", "Acme Co", "SA", "Riyadh", "Supply activities",
					"300000000000003", "1010101010", "King Fahd Rd", "1234", "Olaya", "12345",
					tc.csrLen, tc.prodLen, tc.registeredAt, tc.zatcaStatus, tc.onboardedAtVal,
					tc.onboardState, tc.lastError,
					"Main Branch", int32(1), int32(2), now, now,
				))
			mock.ExpectQuery(`SELECT id, username FROM user WHERE id IN \(\?,\?\)`).
				WithArgs(int32(1), int32(2)).
				WillReturnRows(sqlmock.NewRows([]string{"id", "username"}).
					AddRow(int32(1), "alice").
					AddRow(int32(2), "bob"))

			h := New(sqlDB, db.New(sqlDB), nil)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Params = gin.Params{{Key: "id", Value: "7"}}
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v2/branch/7/zatca", nil)

			h.GetBranchZatcaConfig(c)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
			}

			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal response: %v (body=%s)", err, w.Body.String())
			}

			for _, key := range requiredKeys {
				if _, ok := body[key]; !ok {
					t.Fatalf("missing expected JSON key %q in response: %+v", key, body)
				}
			}
			if body["onboard_state"] != tc.onboardState {
				t.Fatalf("onboard_state = %v; want %q", body["onboard_state"], tc.onboardState)
			}
			if body["last_error"] != tc.lastError {
				t.Fatalf("last_error = %v; want %q", body["last_error"], tc.lastError)
			}
			if body["zatca_status"] != float64(tc.zatcaStatus) {
				t.Fatalf("zatca_status = %v; want %d", body["zatca_status"], tc.zatcaStatus)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOnboardBranchZatcaReturnsAcceptedJSONWithoutMutatingOnboardState(t *testing.T) {
	gin.SetMode(gin.TestMode)

	startPublisher := func(t *testing.T) (*ZatcaPublisher, func()) {
		t.Helper()
		srv := startFakeNATSServer(t, "127.0.0.1:0", `{"accepted":true}`)
		pub, err := newZATCAPublisher(
			"nats://"+srv.addr, "acme_db", "acme", "", "",
			nats.ReconnectWait(25*time.Millisecond),
			nats.ReconnectJitter(0, 0),
		)
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		waitForCondition(t, 3*time.Second, func() bool { return pub.nc.IsConnected() }, "NATS client did not connect")
		return pub, func() {
			pub.Close()
			srv.Close()
		}
	}

	assertAcceptedJSON := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v (body=%q)", err, w.Body.String())
		}
		if body["detail"] != "onboarding accepted" {
			t.Fatalf("detail = %v; want %q", body["detail"], "onboarding accepted")
		}
		if body["processing"] != true {
			t.Fatalf("processing = %v; want true", body["processing"])
		}
		if body["zatca_status"] != float64(ZatcaStatusNotActive) {
			t.Fatalf("zatca_status = %v; want %d", body["zatca_status"], ZatcaStatusNotActive)
		}
		if body["onboard_state"] != "csr" {
			t.Fatalf("onboard_state = %v; want %q", body["onboard_state"], "csr")
		}
	}

	newOnboardContext := func(branchID string) (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: branchID}}
		c.Set("decoded_jwt", &model.Claims{Id: 42, Username: "admin", Role: RoleAdmin})
		c.Set("user_role", RoleAdmin)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v2/branch/"+branchID+"/zatca/onboard", bytes.NewBufferString(`{"otp":"123456"}`))
		c.Request.Header.Set("Content-Type", "application/json")
		return c, w
	}

	t.Run("returns 200 accepted JSON and leaves branch_zatca_config writes solely to zatca-daemon", func(t *testing.T) {
		pub, cleanup := startPublisher(t)
		defer cleanup()

		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		// Only the audit_logs insert is expected; any unexpected UPDATE branch_zatca_config
		// fails sqlmock immediately, enforcing single-writer ownership in zatca-daemon.
		mock.ExpectExec("INSERT INTO audit_logs").
			WillReturnResult(sqlmock.NewResult(1, 1))

		h := New(sqlDB, db.New(sqlDB), pub)
		c, w := newOnboardContext("7")
		h.OnboardBranchZatca(c)

		assertAcceptedJSON(t, w)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("still returns 200 accepted JSON if best-effort audit write fails", func(t *testing.T) {
		pub, cleanup := startPublisher(t)
		defer cleanup()

		sqlDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()

		mock.ExpectExec("INSERT INTO audit_logs").
			WillReturnError(errors.New("transient audit error"))

		h := New(sqlDB, db.New(sqlDB), pub)
		c, w := newOnboardContext("7")
		h.OnboardBranchZatca(c)

		assertAcceptedJSON(t, w)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestUpdateBranchZatcaConfigDoesNotClobberOnboardStateOrLastError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)

	var updateSQL string
	sqlDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expectedSQL, actualSQL string) error {
		if strings.Contains(actualSQL, "INSERT INTO branch_zatca_config") {
			updateSQL = actualSQL
		}
		re, err := regexp.Compile(expectedSQL)
		if err != nil {
			return err
		}
		if !re.MatchString(actualSQL) {
			return errors.New("SQL did not match expected pattern: " + actualSQL)
		}
		return nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM branches WHERE id = \?`).
		WithArgs(uint32(7)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`FROM branch_zatca_config as config`).
		WithArgs(uint32(7)).
		WillReturnRows(sqlmock.NewRows(zatcaBranchConfigColumns()).AddRow(
			"300000000000003", "Riyadh", "Acme Co", "SA", "Riyadh", "Supply activities",
			"300000000000003", "1010101010", "King Rd", "1", "Olaya", "12345",
			int32(0), int32(0), nil, int8(3), nil,
			"failed", "prior OTP error",
			"Branch 7", int32(1), int32(1), now, now,
		))
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO branch_zatca_config`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO audit_logs`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	h := New(sqlDB, db.New(sqlDB), nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "7"}}
	c.Set("decoded_jwt", &model.Claims{Id: 5, Username: "admin", Role: RoleAdmin})
	c.Set("user_role", RoleAdmin)
	c.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/v2/branch/7/zatca",
		strings.NewReader(`{"csr_org_name":"Acme Updated","seller_vat":"300000000000003","zatca_status":3}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.UpdateBranchZatcaConfig(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
	}
	if strings.Contains(updateSQL, "onboard_state") || strings.Contains(updateSQL, "last_error") {
		t.Fatalf("UpdateZatcaBranchConfig must not clobber onboard_state or last_error; SQL=%s", updateSQL)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
