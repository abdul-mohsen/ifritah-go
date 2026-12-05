package handlers

import (
	"context"
	"database/sql"
	"log"
	"math"

	"ifritah/web-service-gin/pkg/observability"
)

// actorUserIDPtr returns the authenticated actor's user ID from ctx as *int32,
// or nil when no valid positive int32 user ID is present.
func actorUserIDPtr(ctx context.Context) *int32 {
	uid, ok := observability.UserIDFromContext(ctx)
	if !ok || uid <= 0 || uid > math.MaxInt32 {
		return nil
	}
	v := int32(uid)
	return &v
}

// actorUserIDPtrOrFallback returns actorUserIDPtr(ctx), falling back to fallback
// when ctx has no actor ID and fallback is positive.
func actorUserIDPtrOrFallback(ctx context.Context, fallback int32) *int32 {
	if p := actorUserIDPtr(ctx); p != nil {
		return p
	}
	if fallback > 0 {
		v := fallback
		return &v
	}
	return nil
}

// actorNullInt32 returns the authenticated actor's user ID from ctx as sql.NullInt32
// for raw SQL ExecContext parameters.
func actorNullInt32(ctx context.Context) sql.NullInt32 {
	if p := actorUserIDPtr(ctx); p != nil {
		return sql.NullInt32{Int32: *p, Valid: true}
	}
	return sql.NullInt32{}
}

func int32PtrFromInt(v int) *int32 {
	if v <= 0 || v > math.MaxInt32 {
		return nil
	}
	out := int32(v)
	return &out
}

func int32PtrFromInt32(v int32) *int32 {
	if v <= 0 {
		return nil
	}
	out := v
	return &out
}

// resolveActorNamesBatch looks up usernames for a batch of user IDs in a single query.
// It issues zero DB queries when ids contains no positive values and degrades gracefully
// on lookup failure so detail endpoints never fail solely because of username resolution.
func (h *handler) resolveActorNamesBatch(ctx context.Context, ids []int32) map[int32]string {
	if h == nil || h.queries == nil || len(ids) == 0 {
		return nil
	}
	seen := make(map[int32]struct{})
	unique := make([]int32, 0)
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil
	}
	rows, err := h.queries.GetUsernamesByIDs(ctx, unique)
	if err != nil {
		log.Printf("resolveActorNamesBatch: %s", sanitizeForLog(err.Error()))
		return nil
	}
	names := make(map[int32]string, len(rows))
	for _, r := range rows {
		if r.Username != "" {
			names[r.ID] = r.Username
		}
	}
	return names
}

// resolveActorNames resolves created_by_name and updated_by_name for an entity.
// When both IDs are nil or non-positive, no database query is executed.
func (h *handler) resolveActorNames(ctx context.Context, createdBy, updatedBy *int32) (string, string) {
	ids := make([]int32, 0, 2)
	if createdBy != nil && *createdBy > 0 {
		ids = append(ids, *createdBy)
	}
	if updatedBy != nil && *updatedBy > 0 {
		ids = append(ids, *updatedBy)
	}
	if len(ids) == 0 {
		return "", ""
	}
	names := h.resolveActorNamesBatch(ctx, ids)
	var createdName, updatedName string
	if createdBy != nil {
		createdName = names[*createdBy]
	}
	if updatedBy != nil {
		updatedName = names[*updatedBy]
	}
	return createdName, updatedName
}
