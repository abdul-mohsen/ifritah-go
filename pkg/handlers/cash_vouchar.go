package handlers

import (
	"database/sql"
	"errors"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

// ============================================================================
// Cash Voucher CRUD + Workflow (سند صرف / سند قبض / سند صرف صندوق)
// ============================================================================
//
// Endpoints:
//   POST   /api/v2/cash_voucher/all           → ListCashVouchers
//   GET    /api/v2/cash_voucher/:id            → GetCashVoucher
//   POST   /api/v2/cash_voucher               → CreateCashVoucher
//   PUT    /api/v2/cash_voucher/:id            → UpdateCashVoucher
//   DELETE /api/v2/cash_voucher/:id            → DeleteCashVoucher
//   POST   /api/v2/cash_voucher/:id/approve    → ApproveCashVoucher
//   POST   /api/v2/cash_voucher/:id/post       → PostCashVoucher
//
// DATABASE: Run api_docs/cash_voucher/schema.sql first
//
// Workflow: Draft (0) → Approved (1) → Posted (2)
//   - Only draft vouchers can be edited/deleted
//   - Approve requires manager+ role
//   - Post is irreversible
//
// Follows patterns from: store.go.txt, branch.go.txt
// ============================================================================

// --- Request / Response types (local to this file) ---

type cashVoucherListRequest struct {
	// New cursor pagination keys.
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor"`
	Sort   string `json:"sort"`
	Dir    string `json:"dir"`
	// Legacy keys — accepted for backwards compat, ignored once Cursor != "".
	PageNumber int `json:"page_number"`
	PageSize   int `json:"page_size"`

	Query       string `json:"query"`
	VoucherType string `json:"voucher_type"` // "disbursement", "receipt", or "" for all
	// State filter. nil/negative = "any". 0=draft, 1=approved, 2=posted.
	State *int `json:"state"`
	// Typed-filter chip — prefix LIKE on voucher_number.
	SequenceNumber *string `json:"sequence_number"`
}

type cashVoucherCreateRequest struct {
	VoucherType          string          `json:"voucher_type" binding:"required"`
	EffectiveDate        time.Time       `json:"effective_date" binding:"required"`
	Amount               decimal.Decimal `json:"amount" binding:"required"`
	PaymentMethod        string          `json:"payment_method"`
	RecipientType        string          `json:"recipient_type" binding:"required"`
	RecipientID          *int32          `json:"recipient_id"`
	RecipientName        string          `json:"recipient_name" binding:"required"`
	ReferenceType        *string         `json:"reference_type"`
	ReferenceID          *int32          `json:"reference_id"`
	Description          *string         `json:"description"`
	Note                 *string         `json:"note"`
	BankName             *string         `json:"bank_name"`
	BankAccount          *string         `json:"bank_account"`
	TransactionReference *string         `json:"transaction_reference"`
	StoreID              int32           `json:"store_id" binding:"required"`
	BranchID             uint32          `json:"branch_id" binding:"required"`
}

type cashVoucherListItem struct {
	ID            int       `json:"id"`
	VoucherNumber int       `json:"voucher_number"`
	VoucherType   string    `json:"voucher_type"`
	EffectiveDate time.Time `json:"effective_date"`
	Amount        string    `json:"amount"` // string for decimal precision
	PaymentMethod string    `json:"payment_method"`
	State         int       `json:"state"`
	ReferenceType *string   `json:"reference_type"`
	ReferenceID   *int      `json:"reference_id"`
	RecipientType string    `json:"recipient_type"`
	RecipientID   *int      `json:"recipient_id"`
	RecipientName string    `json:"recipient_name"`
	Description   *string   `json:"description"`
	StoreID       int       `json:"store_id"`
	MerchantID    int       `json:"merchant_id"`
	CreatedBy     int       `json:"created_by"`
	CreatedAt     time.Time `json:"created_at"`
}

type cashVoucherDetail struct {
	ID                   int        `json:"id"`
	VoucherNumber        int        `json:"voucher_number"`
	VoucherType          string     `json:"voucher_type"`
	EffectiveDate        time.Time  `json:"effective_date"`
	Amount               string     `json:"amount"`
	PaymentMethod        string     `json:"payment_method"`
	State                int        `json:"state"`
	ReferenceType        *string    `json:"reference_type"`
	ReferenceID          *int       `json:"reference_id"`
	RecipientType        string     `json:"recipient_type"`
	RecipientID          *int       `json:"recipient_id"`
	RecipientName        string     `json:"recipient_name"`
	Description          *string    `json:"description"`
	Note                 *string    `json:"note"`
	BankName             *string    `json:"bank_name"`
	BankAccount          *string    `json:"bank_account"`
	TransactionReference *string    `json:"transaction_reference"`
	StoreID              int        `json:"store_id"`
	MerchantID           int        `json:"merchant_id"`
	BranchID             *int       `json:"branch_id"`
	CreatedBy            int        `json:"created_by"`
	UpdatedBy            *int32     `json:"updated_by"`
	CreatedByName        string     `json:"created_by_name,omitempty"`
	UpdatedByName        string     `json:"updated_by_name,omitempty"`
	ApprovedBy           *int       `json:"approved_by"`
	ApprovedAt           *time.Time `json:"approved_at"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

// ── List ────────────────────────────────────────────────────────────────────

const cashVoucherListSort = "-effective_date"

const cashVoucherListQuery = `
	SELECT id, voucher_number, voucher_type, effective_date, amount,
	       payment_method, state, reference_type, reference_id,
	       recipient_type, recipient_id, recipient_name,
	       description, store_id, merchant_id, created_by, created_at
	FROM cash_voucher
	WHERE merchant_id = ?
	  AND (? = '' OR voucher_type = ?)
	  AND (? < 0 OR state = ?)
	  AND (? = '' OR (recipient_name LIKE ? OR description LIKE ? OR note LIKE ?))
	  AND (? = '' OR CAST(voucher_number AS CHAR) LIKE ?)
	  AND (? IS NULL
	       OR effective_date < ?
	       OR (effective_date = ? AND id < ?))
	ORDER BY effective_date DESC, id DESC
	LIMIT ?
`

// validVoucherTypes is the closed set of voucher_type values that
// the FE filter accepts. Anything else gets a 400 — silently
// degrading to "no filter" would mask a typo at the client.
var validVoucherTypes = map[string]struct{}{
	"disbursement": {},
	"receipt":      {},
	"cash_box":     {},
}

// cashVoucherSortCmp removed: sort over the current page is now
// FE-driven (BE returns rows in canonical keyset order only).

// buildCashVoucherListArgs validates filters and returns arguments for the
// static cashVoucherListQuery. Empty values activate the corresponding
// sentinel predicates, so user input never changes the SQL text.
func buildCashVoucherListArgs(req cashVoucherListRequest, merchantID int64, cursorDate *time.Time, cursorID *uint64, limit int) ([]any, error) {
	if req.VoucherType != "" {
		if _, ok := validVoucherTypes[req.VoucherType]; !ok {
			return nil, errInvalidVoucherType
		}
	}

	state := -1
	if req.State != nil && *req.State >= 0 {
		state = *req.State
	}

	queryLike := ""
	if req.Query != "" {
		queryLike = "%" + req.Query + "%"
	}

	sequencePrefix := ""
	if vp := buildPlainPrefixFilter(req.SequenceNumber); vp != nil {
		sequencePrefix = *vp
	}

	var cursorDateArg any
	var cursorIDArg any
	if cursorDate != nil && cursorID != nil {
		cursorDateArg = *cursorDate
		cursorIDArg = *cursorID
	}

	return []any{
		merchantID,
		req.VoucherType, req.VoucherType,
		state, state,
		req.Query, queryLike, queryLike, queryLike,
		sequencePrefix, sequencePrefix,
		cursorDateArg, cursorDateArg, cursorDateArg, cursorIDArg,
		limit + 1,
	}, nil
}

// errInvalidVoucherType is returned by buildCashVoucherListArgs when
// the FE supplies a voucher_type outside validVoucherTypes. It's a
// sentinel — handlers map it to a 400 with the localised message.
var errInvalidVoucherType = errors.New("invalid voucher type")

// ListCashVouchers returns a cursor-paginated page of cash vouchers
// scoped to the calling merchant. Sort key: (effective_date DESC, id
// DESC), backed by idx_cv_keyset (migration 0003).
// POST /api/v2/cash_voucher/all
func (h *handler) ListCashVouchers(c *gin.Context) {
	var req cashVoucherListRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		req = cashVoucherListRequest{}
	}

	listReq := pagination.ListRequest{
		Limit:      req.Limit,
		Cursor:     req.Cursor,
		Sort:       req.Sort,
		Dir:        req.Dir,
		PageNumber: req.PageNumber,
		PageSize:   req.PageSize,
	}
	if err := listReq.Validate(cashVoucherListSort); err != nil {
		log.Printf("ListCashVouchers: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}

	cur, _ := listReq.DecodedCursor()
	cursorDate, cursorID, ok := cursorDateAndID(cur)
	if !ok {
		log.Printf("ListCashVouchers: malformed cursor")
		c.Status(http.StatusBadRequest)
		return
	}

	limit := listReq.EffectiveLimit()
	merchantID := getMerchantID(c)

	args, err := buildCashVoucherListArgs(req, merchantID, cursorDate, cursorID, limit)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "نوع السند غير صالح"})
		return
	}

	rows, err := h.DB.Query(cashVoucherListQuery, args...)
	if err != nil {
		log.Printf("ERROR ListCashVouchers query: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في قراءة البيانات"})
		return
	}
	defer rows.Close()

	items := make([]cashVoucherListItem, 0)
	for rows.Next() {
		var v cashVoucherListItem
		err := rows.Scan(
			&v.ID, &v.VoucherNumber, &v.VoucherType, &v.EffectiveDate, &v.Amount,
			&v.PaymentMethod, &v.State, &v.ReferenceType, &v.ReferenceID,
			&v.RecipientType, &v.RecipientID, &v.RecipientName,
			&v.Description, &v.StoreID, &v.MerchantID, &v.CreatedBy, &v.CreatedAt,
		)
		if err != nil {
			log.Printf("ERROR ListCashVouchers scan: %v", err)
			continue
		}
		items = append(items, v)
	}

	envelope := pagination.BuildEnvelope(
		items,
		limit,
		cashVoucherListSort,
		func(v cashVoucherListItem) []any {
			return []any{v.EffectiveDate.UTC().Format(time.RFC3339Nano), int64(v.ID)}
		},
	)
	c.JSON(http.StatusOK, envelope)
}

// ── Detail ──────────────────────────────────────────────────────────────────

// GetCashVoucher returns a single cash voucher by ID.
// GET /api/v2/cash_voucher/:id
func (h *handler) GetCashVoucher(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("GetCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "معرّف غير صالح"})
		return
	}

	merchantID := getMerchantID(c)
	var v cashVoucherDetail

	err = h.DB.QueryRow(`
		SELECT id, voucher_number, voucher_type, effective_date, amount,
		       payment_method, state, reference_type, reference_id,
		       recipient_type, recipient_id, recipient_name,
		       description, note, bank_name, bank_account, transaction_reference,
		       store_id, merchant_id, branch_id,
		       created_by, updated_by, approved_by, approved_at, created_at, updated_at
		FROM cash_voucher
		WHERE id = ? AND merchant_id = ?
	`, id, merchantID).Scan(
		&v.ID, &v.VoucherNumber, &v.VoucherType, &v.EffectiveDate, &v.Amount,
		&v.PaymentMethod, &v.State, &v.ReferenceType, &v.ReferenceID,
		&v.RecipientType, &v.RecipientID, &v.RecipientName,
		&v.Description, &v.Note, &v.BankName, &v.BankAccount, &v.TransactionReference,
		&v.StoreID, &v.MerchantID, &v.BranchID,
		&v.CreatedBy, &v.UpdatedBy, &v.ApprovedBy, &v.ApprovedAt, &v.CreatedAt, &v.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"detail": "السند غير موجود"})
		} else {
			log.Printf("ERROR GetCashVoucher: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في قراءة البيانات"})
		}
		return
	}

	v.CreatedByName, v.UpdatedByName = h.resolveActorNames(c.Request.Context(), int32PtrFromInt(v.CreatedBy), v.UpdatedBy)
	c.JSON(http.StatusOK, v)
}

// ── Create ──────────────────────────────────────────────────────────────────

// CreateCashVoucher creates a new cash voucher in draft state.
// POST /api/v2/cash_voucher
func (h *handler) CreateCashVoucher(c *gin.Context) {
	var req cashVoucherCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Printf("CreateCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "بيانات غير صالحة: " + err.Error()})
		return
	}

	// Validate fields
	if err := validateCashVoucherRequest(&req); err != nil {
		log.Printf("CreateCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}

	merchantID := int32(getMerchantID(c))
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	effectiveDate := req.EffectiveDate

	// Verify store exists
	var storeExists int
	h.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM store WHERE id = ?",
		req.StoreID).Scan(&storeExists)
	if storeExists == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "المخزن غير موجود"})
		return
	}

	// Get next voucher number for this merchant (atomic)
	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR CreateCashVoucher begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في إنشاء السند"})
		return
	}
	defer tx.Rollback()

	var nextNumber int
	err = tx.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(voucher_number), 0) + 1 FROM cash_voucher WHERE merchant_id = ?",
		merchantID,
	).Scan(&nextNumber)
	if err != nil {
		log.Printf("ERROR CreateCashVoucher next_number: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في إنشاء السند"})
		return
	}

	// Default payment method
	paymentMethod := req.PaymentMethod
	if paymentMethod == "" {
		paymentMethod = "cash"
	}

	qtx := h.queries.WithTx(tx)

	arg := db.CreateCashVoucherParams{
		VoucherNumber:        int32(nextNumber),
		VoucherType:          db.CashVoucherVoucherType(req.VoucherType),
		EffectiveDate:        effectiveDate,
		Amount:               req.Amount,
		PaymentMethod:        db.CashVoucherPaymentMethod(paymentMethod),
		ReferenceType:        req.ReferenceType,
		ReferenceID:          req.ReferenceID,
		RecipientType:        db.CashVoucherRecipientType(req.RecipientType),
		RecipientID:          req.RecipientID,
		RecipientName:        req.RecipientName,
		Description:          req.Description,
		Note:                 req.Note,
		BankName:             req.BankName,
		BankAccount:          req.BankAccount,
		TransactionReference: req.TransactionReference,
		StoreID:              req.StoreID,
		MerchantID:           merchantID,
		BranchID:             &req.BranchID,
		CreatedBy:            merchantID,
		// ApprovedBy stays nil: a new voucher starts in Draft (state=0) and
		// has not gone through ApproveCashVoucher yet, so there is no
		// approver to record.
		ApprovedBy: nil,
		UpdatedBy:  actorUserIDPtrOrFallback(ctx, merchantID),
	}
	result, err := qtx.CreateCashVoucher(c.Request.Context(), arg)

	if err != nil {
		log.Printf("ERROR CreateCashVoucher insert: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في إنشاء السند"})
		return
	}

	id, _ := result.LastInsertId()
	if err := audit.Record(handlerAuditContext(c), tx, audit.Entry{
		BranchID:   uint64FromUint32Ptr(req.BranchID),
		StoreID:    uint64FromInt32Ptr(req.StoreID),
		EntityType: "cash_voucher",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "create",
		NewValues: map[string]any{
			"voucher_number": nextNumber,
			"voucher_type":   req.VoucherType,
			"amount":         req.Amount.String(),
			"payment_method": paymentMethod,
			"state":          0,
			"recipient_type": req.RecipientType,
			"recipient_name": req.RecipientName,
			"store_id":       req.StoreID,
			"branch_id":      req.BranchID,
		},
	}); err != nil {
		log.Printf("ERROR CreateCashVoucher audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في إنشاء السند"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR CreateCashVoucher commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في إنشاء السند"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"id":             id,
		"voucher_number": nextNumber,
	})
}

// ── Update ──────────────────────────────────────────────────────────────────

// UpdateCashVoucher updates a draft cash voucher.
// PUT /api/v2/cash_voucher/:id
func (h *handler) UpdateCashVoucher(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("UpdateCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "معرّف غير صالح"})
		return
	}

	var req cashVoucherCreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Printf("UpdateCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "بيانات غير صالحة: " + err.Error()})
		return
	}

	if err := validateCashVoucherRequest(&req); err != nil {
		log.Printf("UpdateCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}

	merchantID := getMerchantID(c)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	effectiveDate := req.EffectiveDate

	paymentMethod := req.PaymentMethod
	if paymentMethod == "" {
		paymentMethod = "cash"
	}

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR UpdateCashVoucher begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
		return
	}
	defer tx.Rollback()

	// Lock and capture previous state + fields inside tx for accurate diff and race safety.
	var (
		currentState     int
		oldVoucherType   string
		oldAmount        decimal.Decimal
		oldPaymentMethod string
		oldRecipientType string
		oldRecipientName string
		oldStoreID       int32
		oldBranchID      sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, `
		SELECT state, voucher_type, amount, payment_method,
		       recipient_type, recipient_name, store_id, branch_id
		FROM cash_voucher
		WHERE id = ? AND merchant_id = ?
		FOR UPDATE
	`, id, merchantID).Scan(
		&currentState, &oldVoucherType, &oldAmount, &oldPaymentMethod,
		&oldRecipientType, &oldRecipientName, &oldStoreID, &oldBranchID,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"detail": "السند غير موجود"})
		} else {
			log.Printf("ERROR UpdateCashVoucher check: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
		}
		return
	}
	if currentState != 0 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "لا يمكن تعديل سند غير مسودة"})
		return
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE cash_voucher SET
			voucher_type = ?,
			effective_date = ?,
			amount = ?,
			payment_method = ?,
			reference_type = ?,
			reference_id = ?,
			recipient_type = ?,
			recipient_id = ?,
			recipient_name = ?,
			description = ?,
			note = ?,
			bank_name = ?,
			bank_account = ?,
			transaction_reference = ?,
			store_id = ?,
			updated_by = ?
		WHERE id = ? AND merchant_id = ? AND state = 0
	`,
		req.VoucherType, effectiveDate, req.Amount, paymentMethod,
		req.ReferenceType, req.ReferenceID,
		req.RecipientType, req.RecipientID, req.RecipientName,
		req.Description, req.Note, req.BankName, req.BankAccount, req.TransactionReference,
		req.StoreID, actorNullInt32(ctx),
		id, merchantID,
	)
	if err != nil {
		log.Printf("ERROR UpdateCashVoucher: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR UpdateCashVoucher rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
		return
	}
	// Under MySQL default ClientFoundRows=false, an identical PUT on the locked draft row
	// reports 0 affected rows. Commit cleanly as a no-op without writing a phantom audit entry.
	if affected == 0 {
		if err := tx.Commit(); err != nil {
			log.Printf("ERROR UpdateCashVoucher commit: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "updated"})
		return
	}

	var branchIDPtr *uint64
	if oldBranchID.Valid && oldBranchID.Int64 > 0 {
		bid := uint64(oldBranchID.Int64)
		branchIDPtr = &bid
	}

	if err := audit.Record(ctx, tx, audit.Entry{
		BranchID:   branchIDPtr,
		StoreID:    uint64FromInt32Ptr(req.StoreID),
		EntityType: "cash_voucher",
		EntityID:   strconv.Itoa(id),
		Action:     "update",
		OldValues: map[string]any{
			"voucher_type":   oldVoucherType,
			"amount":         oldAmount.String(),
			"payment_method": oldPaymentMethod,
			"recipient_type": oldRecipientType,
			"recipient_name": oldRecipientName,
			"store_id":       oldStoreID,
		},
		NewValues: map[string]any{
			"voucher_type":   req.VoucherType,
			"amount":         req.Amount.String(),
			"payment_method": paymentMethod,
			"recipient_type": req.RecipientType,
			"recipient_name": req.RecipientName,
			"store_id":       req.StoreID,
		},
	}); err != nil {
		log.Printf("ERROR UpdateCashVoucher audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR UpdateCashVoucher commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في تحديث السند"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "updated"})
}

// ── Delete ──────────────────────────────────────────────────────────────────

// DeleteCashVoucher deletes a draft cash voucher.
// DELETE /api/v2/cash_voucher/:id
func (h *handler) DeleteCashVoucher(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("DeleteCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "معرّف غير صالح"})
		return
	}

	merchantID := getMerchantID(c)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR DeleteCashVoucher begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في حذف السند"})
		return
	}
	defer tx.Rollback()

	// Lock row inside tx and verify draft state before deleting.
	var currentState int
	err = tx.QueryRowContext(ctx,
		"SELECT state FROM cash_voucher WHERE id = ? AND merchant_id = ? FOR UPDATE",
		id, merchantID,
	).Scan(&currentState)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"detail": "السند غير موجود"})
		} else {
			log.Printf("ERROR DeleteCashVoucher check: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في حذف السند"})
		}
		return
	}
	if currentState != 0 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "لا يمكن حذف سند غير مسودة"})
		return
	}

	res, err := tx.ExecContext(ctx,
		"DELETE FROM cash_voucher WHERE id = ? AND merchant_id = ? AND state = 0",
		id, merchantID,
	)
	if err != nil {
		log.Printf("ERROR DeleteCashVoucher: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في حذف السند"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR DeleteCashVoucher rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في حذف السند"})
		return
	}
	if affected == 0 {
		c.JSON(http.StatusConflict, gin.H{"detail": "لا يمكن حذف سند غير مسودة"})
		return
	}

	if err := audit.Record(ctx, tx, audit.Entry{
		EntityType: "cash_voucher",
		EntityID:   strconv.Itoa(id),
		Action:     "delete",
		OldValues:  map[string]any{"state": currentState},
	}); err != nil {
		log.Printf("ERROR DeleteCashVoucher audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في حذف السند"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR DeleteCashVoucher commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في حذف السند"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "deleted"})
}

// ── Approve ─────────────────────────────────────────────────────────────────

// ApproveCashVoucher transitions a draft voucher to approved (0 → 1).
// POST /api/v2/cash_voucher/:id/approve
// Requires manager or admin role.
func (h *handler) ApproveCashVoucher(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("ApproveCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "معرّف غير صالح"})
		return
	}

	// Check role (manager+ only)
	role := getUserRole(c)
	if role != "admin" && role != "manager" {
		c.JSON(http.StatusForbidden, gin.H{"detail": "صلاحيات غير كافية — يتطلب مدير أو أعلى"})
		return
	}

	merchantID := getMerchantID(c)
	userID := getUserID(c)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	// Verify voucher exists and is in draft state
	var currentState int
	err = h.DB.QueryRowContext(ctx,
		"SELECT state FROM cash_voucher WHERE id = ? AND merchant_id = ?",
		id, merchantID,
	).Scan(&currentState)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"detail": "السند غير موجود"})
		} else {
			log.Printf("ERROR ApproveCashVoucher check: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في اعتماد السند"})
		}
		return
	}
	if currentState != 0 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "لا يمكن اعتماد سند ليس في حالة مسودة"})
		return
	}

	now := time.Now()
	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR ApproveCashVoucher begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في اعتماد السند"})
		return
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		UPDATE cash_voucher SET state = 1, approved_by = ?, approved_at = ?, updated_by = ?
		WHERE id = ? AND merchant_id = ? AND state = 0
	`, userID, now, actorNullInt32(ctx), id, merchantID)
	if err != nil {
		log.Printf("ERROR ApproveCashVoucher update: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في اعتماد السند"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR ApproveCashVoucher rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في اعتماد السند"})
		return
	}
	if affected == 0 {
		c.JSON(http.StatusConflict, gin.H{"detail": "لا يمكن اعتماد سند ليس في حالة مسودة"})
		return
	}

	if err := audit.Record(ctx, tx, audit.Entry{
		EntityType: "cash_voucher",
		EntityID:   strconv.Itoa(id),
		Action:     "approve",
		OldValues:  map[string]any{"state": 0},
		NewValues:  map[string]any{"state": 1, "approved_by": userID},
	}); err != nil {
		log.Printf("ERROR ApproveCashVoucher audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في اعتماد السند"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR ApproveCashVoucher commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في اعتماد السند"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":     "approved",
		"state":       1,
		"approved_by": userID,
		"approved_at": now.Format(time.RFC3339),
	})
}

// ── Post ────────────────────────────────────────────────────────────────────

// PostCashVoucher transitions an approved voucher to posted (1 → 2).
// POST /api/v2/cash_voucher/:id/post
// This is irreversible — represents the actual cash movement.
func (h *handler) PostCashVoucher(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		log.Printf("PostCashVoucher: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"detail": "معرّف غير صالح"})
		return
	}

	merchantID := getMerchantID(c)
	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	// Verify voucher exists and is in approved state
	var currentState int
	err = h.DB.QueryRowContext(ctx,
		"SELECT state FROM cash_voucher WHERE id = ? AND merchant_id = ?",
		id, merchantID,
	).Scan(&currentState)
	if err != nil {
		if err == sql.ErrNoRows {
			c.JSON(http.StatusNotFound, gin.H{"detail": "السند غير موجود"})
		} else {
			log.Printf("ERROR PostCashVoucher check: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في ترحيل السند"})
		}
		return
	}
	if currentState != 1 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "لا يمكن ترحيل سند غير معتمد"})
		return
	}

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR PostCashVoucher begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في ترحيل السند"})
		return
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		UPDATE cash_voucher SET state = 2, updated_by = ?
		WHERE id = ? AND merchant_id = ? AND state = 1
	`, actorNullInt32(ctx), id, merchantID)
	if err != nil {
		log.Printf("ERROR PostCashVoucher update: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في ترحيل السند"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR PostCashVoucher rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في ترحيل السند"})
		return
	}
	if affected == 0 {
		c.JSON(http.StatusConflict, gin.H{"detail": "لا يمكن ترحيل سند غير معتمد"})
		return
	}

	if err := audit.Record(ctx, tx, audit.Entry{
		EntityType: "cash_voucher",
		EntityID:   strconv.Itoa(id),
		Action:     "post",
		OldValues:  map[string]any{"state": 1},
		NewValues:  map[string]any{"state": 2},
	}); err != nil {
		log.Printf("ERROR PostCashVoucher audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في ترحيل السند"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR PostCashVoucher commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "خطأ في ترحيل السند"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "posted",
		"state":   2,
	})
}

// ── Dashboard Aggregation ───────────────────────────────────────────────────

// GetCashVoucherSummary returns totals for disbursements and receipts.
// Can be called from the dashboard handler to include cash flow stats.
// GET /api/v2/cash_voucher/summary (optional, for dashboard integration)
func (h *handler) GetCashVoucherSummary(c *gin.Context) {
	merchantID := getMerchantID(c)

	var totalDisbursements, totalReceipts float64
	var pendingCount int

	h.DB.QueryRow(`
		SELECT COALESCE(SUM(amount), 0) FROM cash_voucher
		WHERE merchant_id = ? AND voucher_type = 'disbursement' AND state = 2
	`, merchantID).Scan(&totalDisbursements)

	h.DB.QueryRow(`
		SELECT COALESCE(SUM(amount), 0) FROM cash_voucher
		WHERE merchant_id = ? AND voucher_type = 'receipt' AND state = 2
	`, merchantID).Scan(&totalReceipts)

	h.DB.QueryRow(`
		SELECT COUNT(*) FROM cash_voucher
		WHERE merchant_id = ? AND state IN (0, 1)
	`, merchantID).Scan(&pendingCount)

	c.JSON(http.StatusOK, gin.H{
		"total_disbursements": totalDisbursements,
		"total_receipts":      totalReceipts,
		"net_cash_flow":       totalReceipts - totalDisbursements,
		"pending_vouchers":    pendingCount,
	})
}

// ── Helpers ─────────────────────────────────────────────────────────────────

// validateCashVoucherRequest validates the create/update request fields.
func validateCashVoucherRequest(req *cashVoucherCreateRequest) error {
	// Amount must be strictly positive.
	if req.Amount.LessThanOrEqual(decimal.Zero) {
		return &validationError{"المبلغ يجب أن يكون أكبر من صفر"}
	}

	// Voucher type
	if req.VoucherType != "disbursement" && req.VoucherType != "receipt" && req.VoucherType != "cash_box" {
		return &validationError{"نوع السند يجب أن يكون سند صرف أو سند قبض أو سند صرف صندوق"}
	}

	// Recipient type
	validRecipients := map[string]bool{
		"supplier": true, "client": true, "employee": true, "other": true,
	}
	if !validRecipients[req.RecipientType] {
		return &validationError{"نوع المستلم غير صالح"}
	}

	// Payment method
	pm := strings.ToLower(req.PaymentMethod)
	if pm == "" {
		pm = "cash"
		req.PaymentMethod = pm
	}
	if pm != "cash" && pm != "bank_transfer" {
		return &validationError{"طريقة الدفع غير صالحة"}
	}

	// Bank fields required for bank_transfer
	if pm == "bank_transfer" {
		if req.BankName == nil || *req.BankName == "" {
			return &validationError{"اسم البنك مطلوب عند التحويل البنكي"}
		}
		if req.BankAccount == nil || *req.BankAccount == "" {
			return &validationError{"رقم الحساب مطلوب عند التحويل البنكي"}
		}
	}

	return nil
}

// validationError implements the error interface for validation messages.
type validationError struct {
	msg string
}

func (e *validationError) Error() string {
	return e.msg
}

// getMerchantID extracts the merchant_id from the JWT context.
// The JWT middleware sets this from the token claims.
func getMerchantID(c *gin.Context) int64 {
	return GetSessionInfo(c).id
}

// getUserID extracts the user_id from the JWT context.
func getUserID(c *gin.Context) int64 {
	return GetSessionInfo(c).id
}

// getUserRole extracts the role from the JWT context.
func getUserRole(c *gin.Context) string {
	if role, exists := c.Get("user_role"); exists {
		if s, ok := role.(string); ok {
			return s
		}
	}
	return ""
}
