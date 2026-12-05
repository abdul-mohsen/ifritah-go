package handlers

// User management endpoints.
// All endpoints in this file are admin-only and are wired in main.go behind
// handlers.RequireAdmin(). The Login/Register/GetMe handlers live in auth.go.
//
// Routes:
//   GET    /api/v2/users/me           → GetMe                    (any auth)
//   POST   /api/v2/user/all           → ListUsers                (admin) — keyset envelope
//   GET    /api/v2/user/:id           → GetUserByID              (admin)
//   POST   /api/v2/user               → CreateUser               (admin, sets role)
//   PUT    /api/v2/user/:id           → UpdateUser               (admin)
//   DELETE /api/v2/user/:id           → DeleteUser               (admin, soft via is_active)
//   POST   /api/v2/user/:id/password  → AdminResetUserPassword   (admin)

import (
	"database/sql"
	"errors"
	"ifritah/web-service-gin/pkg/audit"
	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/pagination"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

// ── Helpers ────────────────────────────────────────────────────────────────

var allowedRoles = map[string]bool{
	RoleAdmin:    true,
	RoleManager:  true,
	RoleEmployee: true,
}

type userResponse struct {
	ID            int64     `json:"id"`
	Username      string    `json:"username"`
	FullName      string    `json:"full_name"`
	Email         string    `json:"email"`
	Phone         string    `json:"phone"`
	Role          string    `json:"role"`
	IsActive      bool      `json:"is_active"`
	CompanyID     *int64    `json:"company_id"`
	LastLogin     *string   `json:"last_login"`
	CreatedBy     *int32    `json:"created_by"`
	UpdatedBy     *int32    `json:"updated_by"`
	CreatedByName string    `json:"created_by_name,omitempty"`
	UpdatedByName string    `json:"updated_by_name,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// fromListRow / fromAdminRow convert sqlc-generated row types to userResponse.
// LastLogin is `interface{}` on ListUsersRow because the new keyset query
// wraps DATE_FORMAT in CAST(COALESCE(..., ”) AS CHAR(40)) — sqlc can't
// statically prove the result is non-null without extra hints, so we
// runtime-coerce here. NULL becomes "" which buildUserResponse maps back to
// nil on the JSON side, preserving the wire shape.
func fromListRow(r db.ListUsersRow) userResponse {
	ll, _ := r.LastLogin.(string)
	if b, ok := r.LastLogin.([]byte); ok {
		ll = string(b)
	}
	u := buildUserResponse(int64(r.ID), r.Username, r.FullName, r.Email, r.Phone, string(r.Role), r.IsActive, r.CompanyID, ll)
	u.CreatedBy = r.CreatedBy
	u.UpdatedBy = r.UpdatedBy
	u.CreatedAt = r.CreatedAt
	u.UpdatedAt = r.UpdatedAt
	return u
}

func fromAdminRow(r db.GetUserAdminRow) userResponse {
	u := buildUserResponse(int64(r.ID), r.Username, r.FullName, r.Email, r.Phone, string(r.Role), r.IsActive, r.CompanyID, r.LastLogin)
	u.CreatedBy = r.CreatedBy
	u.UpdatedBy = r.UpdatedBy
	u.CreatedAt = r.CreatedAt
	u.UpdatedAt = r.UpdatedAt
	return u
}

func buildUserResponse(id int64, username, fullName, email, phone, role string, isActive bool, companyID *int32, lastLogin string) userResponse {
	u := userResponse{
		ID:       id,
		Username: username,
		FullName: fullName,
		Email:    email,
		Phone:    phone,
		Role:     role,
		IsActive: isActive,
	}
	if companyID != nil {
		cid := int64(*companyID)
		u.CompanyID = &cid
	}
	if lastLogin != "" {
		ll := lastLogin
		u.LastLogin = &ll
	}
	return u
}

// Keyset-paginated user list. Sort: id ASC.
const userListSort = "id"

func (h *handler) ListUsers(c *gin.Context) {
	var req model.PaginationRequest
	c.ShouldBindJSON(&req)

	listReq := pagination.ListRequest{
		Limit:      int(req.Limit),
		Cursor:     req.Cursor,
		Sort:       req.Sort,
		Dir:        req.Dir,
		Query:      req.Query,
		PageNumber: int(req.PageNumber),
		PageSize:   int(req.PageSize),
	}
	if err := listReq.Validate(userListSort); err != nil {
		log.Printf("ListUsers: %v", err)
		c.Status(http.StatusBadRequest)
		return
	}

	cur, _ := listReq.DecodedCursor()
	cursorID := cursorIDOnly(cur)
	limit := listReq.EffectiveLimit()

	queryLike, _ := buildLikeAndDigitsExact(req.Query)
	phonePrefix := buildPlainPrefixFilter(req.Phone)
	emailPrefix := buildPlainPrefixFilter(req.Email)

	var cursorIDPtr *int32
	if cursorID != nil {
		v := int32(*cursorID)
		cursorIDPtr = &v
	}

	params := db.ListUsersParams{
		QueryLike:   queryLike,
		PhonePrefix: phonePrefix,
		EmailPrefix: emailPrefix,
		CursorID:    cursorIDPtr,
		Limit:       int32(limit + 1),
	}

	rows, err := h.queries.ListUsers(c.Request.Context(), params)
	if err != nil {
		log.Printf("ListUsers query: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrListUsers})
		return
	}

	users := make([]userResponse, 0, len(rows))
	for _, r := range rows {
		users = append(users, fromListRow(r))
	}

	envelope := pagination.BuildEnvelope(
		users,
		limit,
		userListSort,
		func(u userResponse) []any { return []any{u.ID} },
	)
	c.JSON(http.StatusOK, envelope)
}

// ── GetUserByID ────────────────────────────────────────────────────────────

func (h *handler) GetUserByID(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrInvalidUserID})
		return
	}
	row, err := h.queries.GetUserAdmin(c.Request.Context(), int32(id))
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"detail": ErrUserNotFound})
		return
	}
	if err != nil {
		log.Printf("GetUserByID: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrFetchUser})
		return
	}
	u := fromAdminRow(row)
	u.CreatedByName, u.UpdatedByName = h.resolveActorNames(c.Request.Context(), u.CreatedBy, u.UpdatedBy)
	c.JSON(http.StatusOK, gin.H{"data": u})
}

// ── CreateUser ─────────────────────────────────────────────────────────────

type adminCreateUserRequest struct {
	Username  string `json:"username"   binding:"required,min=3,max=45"`
	Password  string `json:"password"   binding:"required,min=6"`
	Role      string `json:"role"       binding:"required"`
	FullName  string `json:"full_name"`
	Email     string `json:"email"      binding:"omitempty,email"`
	Phone     string `json:"phone"`
	CompanyID *int64 `json:"company_id"`
	IsActive  *bool  `json:"is_active"`
}

func (h *handler) CreateUser(c *gin.Context) {
	var req adminCreateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": invalidRequestDetail(err)})
		return
	}
	if !allowedRoles[req.Role] {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrInvalidRole + "; expected admin, manager or employee"})
		return
	}
	ctx := c.Request.Context()

	// Default company to the caller's company if not provided.
	var companyID *int32
	if req.CompanyID != nil {
		cid := int32(*req.CompanyID)
		companyID = &cid
	} else {
		cid, err := h.queries.GetUserCompanyID(ctx, int32(GetSessionInfo(c).id))
		if err != nil && err != sql.ErrNoRows {
			log.Printf("CreateUser: lookup caller company_id: %v", err)
		}
		companyID = cid
	}

	// Username uniqueness
	nameCount, err := h.queries.CountUsersByUsername(ctx, req.Username)
	if err != nil {
		log.Printf("CreateUser: username uniqueness check: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDatabase})
		return
	}
	if nameCount > 0 {
		c.JSON(http.StatusConflict, gin.H{"detail": ErrUsernameExists})
		return
	}
	if req.Email != "" {
		email := req.Email
		emailCount, err := h.queries.CountUsersByEmail(ctx, &email)
		if err != nil {
			log.Printf("CreateUser: email uniqueness check: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDatabase})
			return
		}
		if emailCount > 0 {
			c.JSON(http.StatusConflict, gin.H{"detail": ErrEmailExists})
			return
		}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		log.Printf("CreateUser hash: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrHashPassword})
		return
	}

	active := true
	if req.IsActive != nil {
		active = *req.IsActive
	}

	fullName := req.FullName
	auditCtx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(auditCtx)
	tx, err := h.DB.BeginTx(auditCtx, nil)
	if err != nil {
		log.Printf("CreateUser begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrCreateUser})
		return
	}
	defer tx.Rollback()

	actor := actorUserIDPtr(auditCtx)
	res, err := h.queries.WithTx(tx).CreateUserAdmin(auditCtx, db.CreateUserAdminParams{
		Username:  req.Username,
		FullName:  &fullName,
		Password:  string(hash),
		Email:     req.Email,
		Phone:     req.Phone,
		CompanyID: companyID,
		IsActive:  active,
		Role:      db.UserRole(req.Role),
		CreatedBy: actor,
		UpdatedBy: actor,
	})
	if err != nil {
		log.Printf("CreateUser insert: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrCreateUser})
		return
	}
	id, _ := res.LastInsertId()

	if err := audit.Record(auditCtx, tx, audit.Entry{
		EntityType: "user",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "create",
		NewValues: map[string]any{
			"username":   req.Username,
			"full_name":  req.FullName,
			"email":      req.Email,
			"phone":      req.Phone,
			"role":       req.Role,
			"is_active":  active,
			"company_id": companyID,
		},
	}); err != nil {
		log.Printf("CreateUser audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrCreateUser})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("CreateUser commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrCreateUser})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"id":         id,
		"username":   req.Username,
		"role":       req.Role,
		"is_active":  active,
		"company_id": req.CompanyID,
	})
}

// ── UpdateUser ─────────────────────────────────────────────────────────────

type adminUpdateUserRequest struct {
	FullName  *string `json:"full_name"`
	Email     *string `json:"email"      binding:"omitempty,email"`
	Phone     *string `json:"phone"`
	Role      *string `json:"role"`
	IsActive  *bool   `json:"is_active"`
	CompanyID *int64  `json:"company_id"`
}

func (h *handler) UpdateUser(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrInvalidUserID})
		return
	}

	var req adminUpdateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": invalidRequestDetail(err)})
		return
	}
	if req.Role != nil && !allowedRoles[*req.Role] {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrInvalidRole})
		return
	}
	ctx := c.Request.Context()

	// Prevent the only admin from being demoted or deactivated by mistake.
	if (req.Role != nil && *req.Role != RoleAdmin) || (req.IsActive != nil && !*req.IsActive) {
		currentRole, err := h.queries.GetUserRole(ctx, int32(id))
		if err != nil && err != sql.ErrNoRows {
			log.Printf("UpdateUser: lookup current role: %v", err)
		}
		if string(currentRole) == RoleAdmin {
			adminCount, err := h.queries.CountActiveAdmins(ctx)
			if err != nil {
				log.Printf("UpdateUser: count admins: %v", err)
			}
			if adminCount <= 1 {
				c.JSON(http.StatusBadRequest, gin.H{"detail": "cannot demote or deactivate the last admin"})
				return
			}
		}
	}

	// Build the update params: nil pointer / null wrapper ⇒ COALESCE keeps
	// the existing column value. Empty-string email/phone is normalised to
	// NULL to match the previous NULLIF behaviour.
	params := db.UpdateUserAdminParams{ID: int32(id)}
	hasUpdate := false
	if req.FullName != nil {
		params.FullName = req.FullName
		hasUpdate = true
	}
	if req.Email != nil {
		if *req.Email != "" {
			params.Email = req.Email
		}
		hasUpdate = true
	}
	if req.Phone != nil {
		if *req.Phone != "" {
			params.Phone = req.Phone
		}
		hasUpdate = true
	}
	if req.Role != nil {
		params.Role = db.NullUserRole{UserRole: db.UserRole(*req.Role), Valid: true}
		hasUpdate = true
	}
	if req.IsActive != nil {
		params.IsActive = sql.NullBool{Bool: *req.IsActive, Valid: true}
		hasUpdate = true
	}
	if req.CompanyID != nil {
		cid := int32(*req.CompanyID)
		params.CompanyID = &cid
		hasUpdate = true
	}
	if !hasUpdate {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrNoFieldsToUpdate})
		return
	}

	before, beforeErr := h.queries.GetUserAdmin(ctx, int32(id))
	if errors.Is(beforeErr, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"detail": ErrUserNotFound})
		return
	}
	if beforeErr != nil {
		log.Printf("UpdateUser read previous user: %s", sanitizeForLog(beforeErr.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
		return
	}
	oldValues := map[string]any{
		"full_name":  before.FullName,
		"email":      before.Email,
		"phone":      before.Phone,
		"role":       string(before.Role),
		"is_active":  before.IsActive,
		"company_id": before.CompanyID,
	}

	auditCtx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(auditCtx)
	params.UpdatedBy = actorUserIDPtr(auditCtx)
	tx, err := h.DB.BeginTx(auditCtx, nil)
	if err != nil {
		log.Printf("UpdateUser begin tx: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
		return
	}
	defer tx.Rollback()

	res, err := h.queries.WithTx(tx).UpdateUserAdmin(auditCtx, params)
	if err != nil {
		log.Printf("UpdateUser: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
		return
	}
	rows, err := res.RowsAffected()
	if err != nil {
		log.Printf("UpdateUser rows affected: %s", sanitizeForLog(err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
		return
	}
	// Under MySQL default ClientFoundRows=false, an identical PUT on an existing user
	// reports 0 affected rows. Commit cleanly as a no-op without a phantom audit entry.
	if rows == 0 {
		if err := tx.Commit(); err != nil {
			log.Printf("UpdateUser commit: %s", sanitizeForLog(err.Error()))
			c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
			return
		}
		c.JSON(http.StatusOK, gin.H{"detail": "updated"})
		return
	}

	newValues := make(map[string]any, len(oldValues))
	for k, v := range oldValues {
		newValues[k] = v
	}
	if req.FullName != nil {
		newValues["full_name"] = *req.FullName
	}
	if req.Email != nil && *req.Email != "" {
		newValues["email"] = *req.Email
	}
	if req.Phone != nil && *req.Phone != "" {
		newValues["phone"] = *req.Phone
	}
	if req.Role != nil {
		newValues["role"] = *req.Role
	}
	if req.IsActive != nil {
		newValues["is_active"] = *req.IsActive
	}
	if req.CompanyID != nil {
		cid := int32(*req.CompanyID)
		newValues["company_id"] = &cid
	}

	if err := audit.Record(auditCtx, tx, audit.Entry{
		EntityType: "user",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "update",
		OldValues:  oldValues,
		NewValues:  newValues,
	}); err != nil {
		log.Printf("UpdateUser audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("UpdateUser commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrUpdateUser})
		return
	}
	c.JSON(http.StatusOK, gin.H{"detail": "updated"})
}

// ── DeleteUser ─────────────────────────────────────────────────────────────

func (h *handler) DeleteUser(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrInvalidUserID})
		return
	}

	caller := GetSessionInfo(c).id
	if caller == id {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "cannot deactivate your own account"})
		return
	}
	ctx := c.Request.Context()

	// Refuse to deactivate the last active admin.
	role, err := h.queries.GetUserRole(ctx, int32(id))
	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"detail": ErrUserNotFound})
		return
	} else if err != nil {
		log.Printf("DeleteUser lookup: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDeleteUser})
		return
	}
	if string(role) == RoleAdmin {
		adminCount, err := h.queries.CountActiveAdmins(ctx)
		if err != nil {
			log.Printf("DeleteUser: count admins: %v", err)
		}
		if adminCount <= 1 {
			c.JSON(http.StatusBadRequest, gin.H{"detail": "cannot deactivate the last admin"})
			return
		}
	}

	auditCtx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(auditCtx)
	tx, err := h.DB.BeginTx(auditCtx, nil)
	if err != nil {
		log.Printf("DeleteUser begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDeleteUser})
		return
	}
	defer tx.Rollback()

	if err := h.queries.WithTx(tx).DeactivateUser(auditCtx, db.DeactivateUserParams{
		UpdatedBy: actorUserIDPtr(auditCtx),
		ID:        int32(id),
	}); err != nil {
		log.Printf("DeleteUser: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDeleteUser})
		return
	}

	if err := audit.Record(auditCtx, tx, audit.Entry{
		EntityType: "user",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "deactivate",
		OldValues:  map[string]any{"is_active": true, "role": string(role)},
		NewValues:  map[string]any{"is_active": false, "role": string(role)},
	}); err != nil {
		log.Printf("DeleteUser audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDeleteUser})
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("DeleteUser commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrDeleteUser})
		return
	}
	c.JSON(http.StatusOK, gin.H{"detail": "user deactivated"})
}

// ── AdminResetUserPassword ─────────────────────────────────────────────────

type adminResetPasswordRequest struct {
	NewPassword string `json:"new_password" binding:"required,min=6"`
}

func (h *handler) AdminResetUserPassword(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": ErrInvalidUserID})
		return
	}
	var req adminResetPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": invalidRequestDetail(err)})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		log.Printf("AdminResetUserPassword hash: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrHashPassword})
		return
	}
	auditCtx := handlerAuditContext(c)
	c.Request = c.Request.WithContext(auditCtx)
	tx, err := h.DB.BeginTx(auditCtx, nil)
	if err != nil {
		log.Printf("AdminResetUserPassword begin tx: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrResetPassword})
		return
	}
	defer tx.Rollback()

	qtx := h.queries.WithTx(tx)
	res, err := qtx.UpdateUserPassword(auditCtx, db.UpdateUserPasswordParams{
		Password:  string(hash),
		UpdatedBy: actorUserIDPtr(auditCtx),
		ID:        int32(id),
	})
	if err != nil {
		log.Printf("AdminResetUserPassword: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrResetPassword})
		return
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		c.JSON(http.StatusNotFound, gin.H{"detail": ErrUserNotFound})
		return
	}

	// Never store the raw password or bcrypt hash in audit_logs.
	if err := audit.Record(auditCtx, tx, audit.Entry{
		EntityType: "user",
		EntityID:   strconv.FormatInt(id, 10),
		Action:     "reset_password",
		NewValues:  map[string]any{"sessions_revoked": true},
	}); err != nil {
		log.Printf("AdminResetUserPassword audit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrResetPassword})
		return
	}

	// Invalidate all refresh tokens for this user so they have to log in again.
	if err := qtx.DeleteRefreshTokensForUser(auditCtx, int32(id)); err != nil {
		log.Printf("AdminResetUserPassword: revoke refresh tokens: %v", err)
	}

	if err := tx.Commit(); err != nil {
		log.Printf("AdminResetUserPassword commit: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"detail": ErrResetPassword})
		return
	}

	c.JSON(http.StatusOK, gin.H{"detail": "password reset"})
}
