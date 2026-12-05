package handlers

import (
	"database/sql"
	"errors"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/observability"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/attribute"
)

const (
	ZatcaStatusDeleted   = 0
	ZatcaStatusActive    = 1
	ZatcaStatusExpired   = 2
	ZatcaStatusNotActive = 3
)

type OTPRequest struct {
	OTP string `json:"otp" binding:"required"`
}

const branchListSort = "id"

// ── POST /api/v2/branch/all ─────────────────────────────────────────────────
// Cursor-paginated list of branches with store count and ZATCA
// registration status. Sort key: id ASC (matches the pre-cursor ORDER
// BY b.id ascending). Primary key serves the seek directly.

func (h *handler) ListBranches(c *gin.Context) {
	var req struct {
		Limit  int     `json:"limit"`
		Cursor string  `json:"cursor"`
		Sort   string  `json:"sort"`
		Dir    string  `json:"dir"`
		Query  *string `json:"query"`
		Phone  *string `json:"phone"`
		// Legacy keys ignored once Cursor != "".
		PageNumber int `json:"page_number"`
		PageSize   int `json:"page_size"`
	}
	c.ShouldBindJSON(&req)

	listReq := pagination.ListRequest{
		Limit:      req.Limit,
		Cursor:     req.Cursor,
		Sort:       req.Sort,
		Dir:        req.Dir,
		Query:      req.Query,
		PageNumber: req.PageNumber,
		PageSize:   req.PageSize,
	}
	if err := listReq.Validate(branchListSort); err != nil {
		log.Printf("ListBranches: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}

	cur, _ := listReq.DecodedCursor()
	cursorID := cursorIDOnly(cur)

	limit := listReq.EffectiveLimit()

	// Sentinel-filter pattern keeps the SQL effectively static.
	q := ""
	if req.Query != nil {
		q = *req.Query
	}
	qLike := "%" + q + "%"
	phonePrefix := ""
	if prefix := buildPlainPrefixFilter(req.Phone); prefix != nil {
		phonePrefix = *prefix
	}
	cursorValue := uint64(0)
	if cursorID != nil {
		cursorValue = *cursorID
	}

	rows, err := h.DB.Query(`
		SELECT b.id, b.name, COALESCE(b.address,''), COALESCE(b.city,''),
		       COALESCE(b.phone,''), b.company_id, b.manager_id, b.is_active,
		       b.created_at,
		       (SELECT COUNT(*) FROM store s WHERE s.branch_id = b.id) AS store_count,
		       (CASE
		           WHEN LENGTH(COALESCE(bzc.zatca_production_username,'')) > 0 THEN 'registered'
		           WHEN LENGTH(COALESCE(bzc.zatca_csr,'')) > 0 THEN 'compliance_only'
		           ELSE 'not_registered'
		       END) AS zatca_status
		FROM branches b
		LEFT JOIN branch_zatca_config bzc ON bzc.branch_id = b.id
		WHERE (? = '' OR b.name LIKE ? OR COALESCE(b.address,'') LIKE ? OR COALESCE(b.phone,'') LIKE ?)
		  AND (? = '' OR b.phone COLLATE utf8mb4_unicode_ci LIKE ?)
		  AND (? = 0 OR b.id > ?)
		ORDER BY b.id
		LIMIT ?
	`,
		q, qLike, qLike, qLike,
		phonePrefix, phonePrefix,
		cursorValue, cursorValue,
		limit+1,
	)
	if err != nil {
		log.Printf("ERROR ListBranches: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to fetch branches"})
		return
	}
	defer rows.Close()

	type branchRow struct {
		ID          int    `json:"id"`
		Name        string `json:"name"`
		Address     string `json:"address"`
		City        string `json:"city"`
		Phone       string `json:"phone"`
		CompanyID   *int   `json:"company_id"`
		ManagerID   *int   `json:"manager_id"`
		IsActive    bool   `json:"is_active"`
		CreatedAt   string `json:"created_at"`
		StoreCount  int    `json:"store_count"`
		ZatcaStatus string `json:"zatca_status"`
	}

	var branches []branchRow
	for rows.Next() {
		var b branchRow
		if err := rows.Scan(&b.ID, &b.Name, &b.Address, &b.City, &b.Phone,
			&b.CompanyID, &b.ManagerID, &b.IsActive, &b.CreatedAt,
			&b.StoreCount, &b.ZatcaStatus); err != nil {
			log.Printf("ERROR ListBranches scan: %v", err)
			continue
		}
		branches = append(branches, b)
	}

	// Sort over the current page is FE-driven; BE returns rows in
	// the canonical keyset order only.

	envelope := pagination.BuildEnvelope(
		branches,
		limit,
		branchListSort,
		func(b branchRow) []any { return []any{int64(b.ID)} },
	)
	c.JSON(http.StatusOK, envelope)
}

// ── GET /api/v2/branch/:id ──────────────────────────────────────────────────
// Returns a single branch with its linked stores.

func (h *handler) GetBranch(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid branch ID"})
		return
	}

	type storeItem struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	var b struct {
		ID            int         `json:"id"`
		Name          string      `json:"name"`
		Address       string      `json:"address"`
		City          string      `json:"city"`
		Phone         string      `json:"phone"`
		CompanyID     *int        `json:"company_id"`
		ManagerID     *int        `json:"manager_id"`
		IsActive      bool        `json:"is_active"`
		CreatedBy     *int32      `json:"created_by"`
		UpdatedBy     *int32      `json:"updated_by"`
		CreatedByName string      `json:"created_by_name,omitempty"`
		UpdatedByName string      `json:"updated_by_name,omitempty"`
		CreatedAt     string      `json:"created_at"`
		UpdatedAt     string      `json:"updated_at"`
		Stores        []storeItem `json:"stores"`
		StoreCount    int         `json:"store_count"`
	}

	err = h.DB.QueryRow(`
		SELECT id, name, COALESCE(address,''), COALESCE(city,''),
		       COALESCE(phone,''), company_id, manager_id, is_active,
		       created_by, updated_by, created_at, updated_at
		FROM branches WHERE id = ?
	`, id).Scan(&b.ID, &b.Name, &b.Address, &b.City, &b.Phone,
		&b.CompanyID, &b.ManagerID, &b.IsActive,
		&b.CreatedBy, &b.UpdatedBy, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"detail": "branch not found"})
		return
	}

	// Fetch stores linked to this branch
	storeRows, err := h.DB.Query(
		"SELECT id, name FROM store WHERE branch_id = ? ORDER BY id", id,
	)
	if err != nil {
		log.Printf("ERROR GetBranch stores: %v", err)
	}

	var stores []storeItem
	if storeRows != nil {
		defer storeRows.Close()
		for storeRows.Next() {
			var s storeItem
			if err := storeRows.Scan(&s.ID, &s.Name); err == nil {
				stores = append(stores, s)
			}
		}
	}
	if stores == nil {
		stores = []storeItem{}
	}

	b.Stores = stores
	b.StoreCount = len(stores)
	b.CreatedByName, b.UpdatedByName = h.resolveActorNames(c.Request.Context(), b.CreatedBy, b.UpdatedBy)

	c.JSON(http.StatusOK, gin.H{"detail": b})
}

// ── POST /api/v2/branch ────────────────────────────────────────────────────
// Creates a new branch.

func (h *handler) CreateBranch(c *gin.Context) {
	var req struct {
		Name      string `json:"name" binding:"required"`
		Address   string `json:"address"`
		City      string `json:"city"`
		Phone     string `json:"phone"`
		ManagerID *int   `json:"manager_id"`
		IsActive  *bool  `json:"is_active"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "الاسم مطلوب"})
		return
	}

	// Get company_id from authenticated user's session (set in JWT claims)
	companyID := h.getUserCompany(c)

	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)
	actor := actorNullInt32(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR CreateBranch begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create branch"})
		return
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		INSERT INTO branches (name, address, city, phone, company_id, manager_id, is_active, created_by, updated_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, req.Name, req.Address, req.City, req.Phone, companyID, req.ManagerID, isActive, actor, actor)
	if err != nil {
		if IsDuplicate(err) {
			c.JSON(http.StatusConflict, gin.H{"detail": "اسم الفرع موجود بالفعل"})
			return
		}
		log.Printf("ERROR CreateBranch: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create branch"})
		return
	}

	id, _ := result.LastInsertId()
	var branchIDPtr *uint64
	if id > 0 {
		bid := uint64(id)
		branchIDPtr = &bid
	}
	if err := audit.Record(ctx, tx, audit.Entry{
		BranchID:   branchIDPtr,
		EntityType: "branch",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "create",
		NewValues: map[string]any{
			"name":       req.Name,
			"address":    req.Address,
			"city":       req.City,
			"phone":      req.Phone,
			"company_id": companyID,
			"manager_id": req.ManagerID,
			"is_active":  isActive,
		},
	}); err != nil {
		log.Printf("ERROR CreateBranch audit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create branch"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR CreateBranch commit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to create branch"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"detail": gin.H{
			"id":        id,
			"name":      req.Name,
			"address":   req.Address,
			"city":      req.City,
			"phone":     req.Phone,
			"is_active": isActive,
		},
	})
}

// ── PUT /api/v2/branch/:id ──────────────────────────────────────────────────
// Updates an existing branch.

func (h *handler) UpdateBranch(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid branch ID"})
		return
	}

	var req struct {
		Name      string `json:"name" binding:"required"`
		Address   string `json:"address"`
		City      string `json:"city"`
		Phone     string `json:"phone"`
		ManagerID *int   `json:"manager_id"`
		IsActive  *bool  `json:"is_active"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid request"})
		return
	}

	// Get company_id from authenticated user's session (set in JWT claims)
	companyID := h.getUserCompany(c)

	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR UpdateBranch begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update branch"})
		return
	}
	defer tx.Rollback()

	var oldValues map[string]any
	var (
		oldName, oldAddress, oldCity, oldPhone string
		oldCompanyID, oldManagerID             *int
		oldIsActive                            bool
	)
	if scanErr := tx.QueryRowContext(ctx, `
		SELECT name, COALESCE(address,''), COALESCE(city,''), COALESCE(phone,''),
		       company_id, manager_id, is_active
		FROM branches WHERE id = ?
	`, id).Scan(&oldName, &oldAddress, &oldCity, &oldPhone, &oldCompanyID, &oldManagerID, &oldIsActive); scanErr == nil {
		oldValues = map[string]any{
			"name":       oldName,
			"address":    oldAddress,
			"city":       oldCity,
			"phone":      oldPhone,
			"company_id": oldCompanyID,
			"manager_id": oldManagerID,
			"is_active":  oldIsActive,
		}
	} else if scanErr != sql.ErrNoRows {
		log.Printf("UpdateBranch read previous branch: %v", scanErr)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE branches SET name=?, address=?, city=?, phone=?,
		       company_id=?, manager_id=?, is_active=?, updated_by=?
		WHERE id=?
	`, req.Name, req.Address, req.City, req.Phone,
		companyID, req.ManagerID, isActive, actorNullInt32(ctx), id)
	if err != nil {
		log.Printf("ERROR UpdateBranch: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update branch"})
		return
	}
	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR UpdateBranch rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update branch"})
		return
	}
	if affected > 0 {
		var branchIDPtr *uint64
		if id > 0 {
			bid := uint64(id)
			branchIDPtr = &bid
		}
		if err := audit.Record(ctx, tx, audit.Entry{
			BranchID:   branchIDPtr,
			EntityType: "branch",
			EntityID:   strconv.Itoa(id),
			Action:     "update",
			OldValues:  oldValues,
			NewValues: map[string]any{
				"name":       req.Name,
				"address":    req.Address,
				"city":       req.City,
				"phone":      req.Phone,
				"company_id": companyID,
				"manager_id": req.ManagerID,
				"is_active":  isActive,
			},
		}); err != nil {
			log.Printf("ERROR UpdateBranch audit: %s", sanitizeForLog(err.Error()))
			c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update branch"})
			return
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR UpdateBranch commit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to update branch"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"detail": "success"})
}

// ── DELETE /api/v2/branch/:id ───────────────────────────────────────────────
// Deletes a branch. Prevents deletion if it has linked stores.
// branch_zatca_config rows are auto-deleted via ON DELETE CASCADE.

func (h *handler) DeleteBranch(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid branch ID"})
		return
	}

	// Check if branch has stores
	var storeCount int
	h.DB.QueryRow("SELECT COUNT(*) FROM store WHERE branch_id = ?", id).Scan(&storeCount)
	if storeCount > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"detail": "لا يمكن حذف الفرع — يوجد مستودعات مرتبطة به",
		})
		return
	}

	ctx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(ctx)

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR DeleteBranch begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete branch"})
		return
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, "DELETE FROM branches WHERE id = ?", id)
	if err != nil {
		log.Printf("ERROR DeleteBranch: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete branch"})
		return
	}

	affected, err := res.RowsAffected()
	if err != nil {
		log.Printf("ERROR DeleteBranch rows affected: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete branch"})
		return
	}
	if affected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"detail": "branch not found"})
		return
	}

	var branchIDPtr *uint64
	if id > 0 {
		bid := uint64(id)
		branchIDPtr = &bid
	}
	if err := audit.Record(ctx, tx, audit.Entry{
		BranchID:   branchIDPtr,
		EntityType: "branch",
		EntityID:   strconv.Itoa(id),
		Action:     "delete",
	}); err != nil {
		log.Printf("ERROR DeleteBranch audit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete branch"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR DeleteBranch commit: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to delete branch"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"detail": "success"})
}

// ============================================================================
// ZATCA Config (separate table: branch_zatca_config)
// ============================================================================

type branchZatcaConfigResponse struct {
	db.GetZatcaBranchConfigRow
	CreatedByName string `json:"created_by_name,omitempty"`
	UpdatedByName string `json:"updated_by_name,omitempty"`
}

// ── GET /api/v2/branch/:id/zatca ────────────────────────────────────────────
// Returns ZATCA configuration and registration status for a branch.
// Returns config fields + status indicators, NOT actual credentials/private keys.

func (h *handler) GetBranchZatcaConfig(c *gin.Context) {
	branchID, err := parseUint32Param(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid branch ID"})
		return
	}

	config, err := h.queries.GetZatcaBranchConfig(c.Request.Context(), branchID)
	// No config row yet → return empty config with not_registered status
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}

	createdByName, updatedByName := h.resolveActorNames(c.Request.Context(), config.CreatedBy, config.UpdatedBy)
	c.JSON(http.StatusOK, branchZatcaConfigResponse{
		GetZatcaBranchConfigRow: config,
		CreatedByName:           createdByName,
		UpdatedByName:           updatedByName,
	})
}

// ── PUT /api/v2/branch/:id/zatca ────────────────────────────────────────────
// Saves ZATCA configuration for a branch. User-editable fields only.
// Credentials (zatca_csr, zatca_private_key, etc.) are set by the registration CLI.
// Uses INSERT ... ON DUPLICATE KEY UPDATE for upsert.

func (h *handler) UpdateBranchZatcaConfig(c *gin.Context) {
	branchID, err := parseUint32Param(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid branch ID"})
		return
	}

	var req db.UpdateZatcaBranchConfigParams
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid request"})
		return
	}
	if req.BranchID != 0 && req.BranchID != branchID {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "branch_id in body does not match URL parameter"})
		return
	}
	req.BranchID = branchID

	ctx := observability.WithBranchID(handlerAuditContext(c), uint64(branchID))
	c.Set("branch_id", uint64(branchID))
	c.Request = c.Request.WithContext(ctx)
	observability.EnrichSpan(ctx,
		attribute.String("erp.doc_type", "branch_zatca_config"),
		attribute.String("erp.doc_id", strconv.FormatUint(uint64(branchID), 10)),
	)

	// Verify branch exists
	var exists int
	h.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM branches WHERE id = ?", branchID).Scan(&exists)
	if exists == 0 {
		c.JSON(http.StatusNotFound, gin.H{"detail": "branch not found"})
		return
	}

	// Defaults
	if req.CsrCountry == "" {
		req.CsrCountry = "SA"
	}
	if req.BusinessCategory == "" {
		req.BusinessCategory = "Supply activities"
	}

	var oldValues map[string]any
	if prev, prevErr := h.queries.GetZatcaBranchConfig(ctx, branchID); prevErr == nil {
		oldValues = map[string]any{
			"csr_org_identifier": prev.Orgid,
			"csr_org_unit":       prev.Orgunit,
			"csr_org_name":       prev.Orgname,
			"csr_country":        prev.Csrcountry,
			"csr_location":       prev.Csrloc,
			"business_category":  prev.Bizcat,
			"seller_vat":         prev.Vat,
			"seller_crn":         prev.Crn,
			"street":             prev.Street,
			"building":           prev.Building,
			"district":           prev.District,
			"postal_code":        prev.Postal,
			"zatca_status":       prev.ZatcaStatus,
		}
	} else if !errors.Is(prevErr, sql.ErrNoRows) {
		log.Printf("UpdateBranchZatcaConfig read previous config: %v", prevErr)
	}

	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("ERROR UpdateBranchZatcaConfig begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to save ZATCA config"})
		return
	}
	defer tx.Rollback()

	// Upsert: INSERT or UPDATE user-editable fields only
	// Credential fields (zatca_csr, zatca_private_key, etc.) are NOT touched here.
	actor := actorUserIDPtr(ctx)
	req.CreatedBy = actor
	req.UpdatedBy = actor
	if err := h.queries.WithTx(tx).UpdateZatcaBranchConfig(ctx, req); err != nil {
		log.Printf("ERROR UpdateBranchZatcaConfig: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to save ZATCA config"})
		return
	}

	if err := audit.Record(ctx, tx, audit.Entry{
		BranchID:   uint64FromUint32Ptr(branchID),
		EntityType: "branch_zatca_config",
		EntityID:   strconv.FormatUint(uint64(branchID), 10),
		Action:     "update",
		OldValues:  oldValues,
		NewValues: map[string]any{
			"csr_org_identifier": req.CsrOrgIdentifier,
			"csr_org_unit":       req.CsrOrgUnit,
			"csr_org_name":       req.CsrOrgName,
			"csr_country":        req.CsrCountry,
			"csr_location":       req.CsrLocation,
			"business_category":  req.BusinessCategory,
			"seller_vat":         req.SellerVat,
			"seller_crn":         req.SellerCrn,
			"street":             req.Street,
			"building":           req.Building,
			"district":           req.District,
			"postal_code":        req.PostalCode,
			"zatca_status":       req.ZatcaStatus,
		},
	}); err != nil {
		log.Printf("ERROR UpdateBranchZatcaConfig audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to save ZATCA config"})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("ERROR UpdateBranchZatcaConfig commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to save ZATCA config"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"detail": "success"})
}

func (h *handler) OnboardBranchZatca(c *gin.Context) {
	branchID, err := parseUint32Param(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid branch ID"})
		return
	}

	var req OTPRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "OTP required"})
		return
	}

	otp := strings.TrimSpace(req.OTP)
	if len(otp) != 6 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "OTP must be 6 numbers"})
		return
	}
	for _, digit := range otp {
		if digit < '0' || digit > '9' {
			c.JSON(http.StatusBadRequest, gin.H{"detail": "OTP must be 6 numbers"})
			return
		}
	}

	ctx := observability.WithBranchID(handlerAuditContext(c), uint64(branchID))
	c.Set("branch_id", uint64(branchID))
	c.Request = c.Request.WithContext(ctx)
	observability.EnrichSpan(ctx,
		attribute.String("erp.doc_type", "branch_zatca_config"),
		attribute.String("erp.doc_id", strconv.FormatUint(uint64(branchID), 10)),
	)

	if err := h.pub.OnboardBranchContext(ctx, int64(branchID), otp); err != nil {
		writeOnboardError(c, err)
		return
	}

	// zatca-daemon is the sole writer of onboard_state/last_error (it persists
	// onboard_state='csr', last_error=NULL synchronously before replying accepted:true).
	// Never record the OTP anywhere in audit_logs — record only the accepted onboarding request metadata.
	if h.DB != nil {
		if err := audit.Record(ctx, h.DB, audit.Entry{
			BranchID:   uint64FromUint32Ptr(branchID),
			EntityType: "branch_zatca_config",
			EntityID:   strconv.FormatUint(uint64(branchID), 10),
			Action:     "onboard_request",
			NewValues: map[string]any{
				"branch_id": branchID,
				"status":    "accepted",
			},
		}); err != nil {
			log.Printf("OnboardBranchZatca audit failed after daemon accepted onboarding: %s", sanitizeForLog(err.Error()))
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"detail":        "onboarding accepted",
		"processing":    true,
		"zatca_status":  ZatcaStatusNotActive,
		"onboard_state": "csr",
	})
}

// writeOnboardError answers a failed onboarding request. A refusal is 422 with the daemon's reason, and an unavailable,
// unauthenticated, or unresponsive ZATCA/NATS service is 503 with a JSON detail message.
func writeOnboardError(c *gin.Context, err error) {
	var rejected *OnboardRejectedError
	switch {
	case errors.As(err, &rejected):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"detail": rejected.Reason})
	case errors.Is(err, nats.ErrNoResponders):
		log.Printf("ZATCA onboarding has no NATS responder: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"detail": "ZATCA daemon has no onboarding responder on the configured NATS server"})
	case errors.Is(err, nats.ErrTimeout):
		log.Printf("ZATCA onboarding timed out waiting for NATS responder: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"detail": "ZATCA daemon did not respond before the onboarding request timed out"})
	case isNATSAuthError(err):
		log.Printf("ZATCA onboarding NATS authentication failed: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"detail": "ZATCA service NATS authentication failed"})
	case isNATSUnavailableError(err):
		log.Printf("ZATCA onboarding NATS connection unavailable: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"detail": "ZATCA service is currently unavailable; please try again once the ZATCA daemon is running"})
	default:
		log.Printf("onboarding request failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to submit ZATCA onboarding request"})
	}
}
