package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/model"
	"ifritah/web-service-gin/pkg/observability"

	"github.com/gin-gonic/gin"
)

const (
	defaultAuditLogLimit = 50
	maxAuditLogLimit     = 200
)

type auditLogItemResponse struct {
	ID            uint64          `json:"id"`
	OccurredAt    string          `json:"occurred_at"`
	ActorUserID   *int64          `json:"actor_user_id"`
	ActorUsername string          `json:"actor_username"`
	ActorRole     string          `json:"actor_role"`
	BranchID      *uint64         `json:"branch_id"`
	StoreID       *uint64         `json:"store_id"`
	PosID         *string         `json:"pos_id"`
	EntityType    string          `json:"entity_type"`
	EntityID      string          `json:"entity_id"`
	Action        string          `json:"action"`
	OldValues     json.RawMessage `json:"old_values"`
	NewValues     json.RawMessage `json:"new_values"`
	ChangedFields json.RawMessage `json:"changed_fields"`
	Reason        *string         `json:"reason"`
	RequestID     *string         `json:"request_id"`
	TraceID       *string         `json:"trace_id"`
}

type auditLogListResponse struct {
	Items        []auditLogItemResponse `json:"items"`
	HasMore      bool                   `json:"has_more"`
	NextBeforeID *uint64                `json:"next_before_id,omitempty"`
}

// ListAuditLogs returns read-only, reverse-chronological per-tenant ERP audit records.
// Restricted to admin role only.
//
// GET /api/v2/audit-logs
// Query filters: entity_type, entity_id, actor_user_id, action, branch_id,
// from, to, trace_id, limit (default 50, max 200), before_id.
func (h *handler) ListAuditLogs(c *gin.Context) {
	role := authenticatedRole(c)
	if role != RoleAdmin {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"detail":         "insufficient permissions",
			"error":          "forbidden",
			"status":         http.StatusForbidden,
			"required_roles": []string{RoleAdmin},
			"your_role":      role,
		})
		return
	}

	params, limit, err := parseAuditLogQueryParams(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}

	rows, err := h.queries.ListAuditLogs(c.Request.Context(), params)
	if err != nil {
		observability.LoggerFromContext(c.Request.Context()).Error("list audit logs failed", slog.String("error", err.Error()))
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to query audit logs"})
		return
	}

	hasMore := false
	if len(rows) > limit {
		hasMore = true
		rows = rows[:limit]
	}

	items := make([]auditLogItemResponse, 0, len(rows))
	for _, r := range rows {
		items = append(items, toAuditLogItemResponse(r))
	}

	var nextBeforeID *uint64
	if hasMore && len(items) > 0 {
		lastID := items[len(items)-1].ID
		nextBeforeID = &lastID
	}

	c.JSON(http.StatusOK, auditLogListResponse{
		Items:        items,
		HasMore:      hasMore,
		NextBeforeID: nextBeforeID,
	})
}

func parseAuditLogQueryParams(c *gin.Context) (db.ListAuditLogsParams, int, error) {
	params := db.ListAuditLogsParams{}
	limit := defaultAuditLogLimit

	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > maxAuditLogLimit {
			return params, 0, fmt.Errorf("limit must be an integer between 1 and %d", maxAuditLogLimit)
		}
		limit = parsed
	}
	params.Limit = int32(limit + 1)

	if raw := strings.TrimSpace(c.Query("entity_type")); raw != "" {
		v := raw
		params.EntityType = &v
	}
	if raw := strings.TrimSpace(c.Query("entity_id")); raw != "" {
		v := raw
		params.EntityID = &v
	}
	if raw := strings.TrimSpace(c.Query("action")); raw != "" {
		v := raw
		params.Action = &v
	}
	if raw := strings.TrimSpace(c.Query("trace_id")); raw != "" {
		v := strings.ToLower(raw)
		params.TraceID = sql.NullString{String: v, Valid: true}
	}
	if raw := strings.TrimSpace(c.Query("actor_user_id")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			return params, 0, fmt.Errorf("actor_user_id must be a positive integer")
		}
		params.ActorUserID = sql.NullInt64{Int64: parsed, Valid: true}
	}
	if raw := strings.TrimSpace(c.Query("branch_id")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || parsed == 0 {
			return params, 0, fmt.Errorf("branch_id must be a positive integer")
		}
		params.BranchID = &parsed
	}
	if raw := strings.TrimSpace(c.Query("before_id")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || parsed == 0 {
			return params, 0, fmt.Errorf("before_id must be a positive integer")
		}
		params.BeforeID = &parsed
	}
	if raw := strings.TrimSpace(c.Query("from")); raw != "" {
		t, err := parseAuditTimeFilter(raw, false)
		if err != nil {
			return params, 0, fmt.Errorf("invalid from timestamp: %w", err)
		}
		params.FromTime = &t
	}
	if raw := strings.TrimSpace(c.Query("to")); raw != "" {
		t, err := parseAuditTimeFilter(raw, true)
		if err != nil {
			return params, 0, fmt.Errorf("invalid to timestamp: %w", err)
		}
		params.ToTime = &t
	}
	if params.FromTime != nil && params.ToTime != nil && params.FromTime.After(*params.ToTime) {
		return params, 0, fmt.Errorf("from must be before or equal to to")
	}

	return params, limit, nil
}

func parseAuditTimeFilter(raw string, endOfDay bool) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	if parsed, err := time.Parse("2006-01-02", raw); err == nil {
		if endOfDay {
			parsed = parsed.Add(24*time.Hour - time.Microsecond)
		}
		return parsed.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or YYYY-MM-DD")
}

func toAuditLogItemResponse(r db.AuditLog) auditLogItemResponse {
	item := auditLogItemResponse{
		ID:            r.ID,
		OccurredAt:    r.OccurredAt.UTC().Format(time.RFC3339Nano),
		ActorUsername: r.ActorUsername,
		ActorRole:     r.ActorRole,
		BranchID:      r.BranchID,
		StoreID:       r.StoreID,
		PosID:         r.PosID,
		EntityType:    r.EntityType,
		EntityID:      r.EntityID,
		Action:        r.Action,
		OldValues:     nullableRawJSON(r.OldValues),
		NewValues:     nullableRawJSON(r.NewValues),
		ChangedFields: nullableRawJSON(r.ChangedFields),
		Reason:        r.Reason,
		RequestID:     r.RequestID,
	}
	if r.ActorUserID.Valid {
		v := r.ActorUserID.Int64
		item.ActorUserID = &v
	}
	if r.TraceID.Valid {
		v := r.TraceID.String
		item.TraceID = &v
	}
	return item
}

func nullableRawJSON(raw sql.NullString) json.RawMessage {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	return json.RawMessage(raw.String)
}

// handlerAuditContext ensures actor and request metadata from gin.Context are present on
// the returned context.Context even when handlers are called directly in tests without
// full HTTP middleware chains.
func handlerAuditContext(c *gin.Context) context.Context {
	ctx := c.Request.Context()
	if reqID := c.GetString("request_id"); reqID != "" && observability.RequestIDFromContext(ctx) == "" {
		ctx = observability.WithRequestID(ctx, reqID)
	}
	var userID int64
	var username, role string
	if uid, ok := observability.UserIDFromContext(ctx); ok {
		userID = uid
	}
	username = observability.UsernameFromContext(ctx)
	role = observability.UserRoleFromContext(ctx)

	if claimsVal, ok := c.Get("decoded_jwt"); ok {
		if claims, ok := claimsVal.(*model.Claims); ok && claims != nil {
			if userID == 0 {
				userID = claims.Id
			}
			if username == "" {
				username = claims.Username
			}
			if role == "" {
				role = claims.Role
			}
		}
	}
	if userID == 0 {
		if uid := c.GetInt64("user_id"); uid != 0 {
			userID = uid
		} else if uid := c.GetInt64("userId"); uid != 0 {
			userID = uid
		}
	}
	if username == "" {
		username = c.GetString("username")
	}
	if role == "" {
		role = c.GetString("user_role")
	}
	return observability.WithActor(ctx, userID, username, role)
}

func uint64FromUint32Ptr(v uint32) *uint64 {
	if v == 0 {
		return nil
	}
	out := uint64(v)
	return &out
}

func uint64FromInt32Ptr(v int32) *uint64 {
	if v <= 0 {
		return nil
	}
	out := uint64(v)
	return &out
}
