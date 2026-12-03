// Package audit provides Odoo-style transactional per-tenant ERP business audit logging.
//
// Record accepts any db.DBTX (*sql.Tx or *sql.DB). Calling Record inside the mutating
// business transaction guarantees atomicity: rolled-back mutations never leave orphan
// audit_logs rows. Sensitive fields (passwords, OTPs, tokens, secrets, private keys,
// CSID credentials, Authorization headers) are recursively stripped before JSON encoding.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	db "ifritah/web-service-gin/pkg/db/gen"
	"ifritah/web-service-gin/pkg/observability"
)

const (
	maxActorUsernameBytes = 255
	maxActorRoleBytes     = 64
	maxPosIDBytes         = 64
	maxEntityTypeBytes    = 64
	maxEntityIDBytes      = 128
	maxActionBytes        = 64
	maxReasonBytes        = 512
	maxRequestIDBytes     = 64
)

// Entry describes one immutable business mutation record to append to audit_logs.
// Actor, branch/store, request_id, and trace_id are automatically populated from
// ctx when omitted.
type Entry struct {
	ActorUserID   *int64
	ActorUsername string
	ActorRole     string
	BranchID      *uint64
	StoreID       *uint64
	PosID         string
	EntityType    string
	EntityID      string
	Action        string
	OldValues     any
	NewValues     any
	ChangedFields []string
	Reason        string
	RequestID     string
	TraceID       string
}

// Record sanitizes entry, computes changed_fields when omitted, enriches missing
// correlation fields from ctx, and inserts one append-only row into audit_logs
// using execer (*sql.Tx or *sql.DB).
func Record(ctx context.Context, execer db.DBTX, entry Entry) error {
	if execer == nil {
		return errors.New("audit: database execer is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	params, err := BuildInsertParams(ctx, entry)
	if err != nil {
		return err
	}
	_, err = db.New(execer).InsertAuditLog(ctx, params)
	if err != nil {
		return fmt.Errorf("audit: insert %s/%s (%s): %w", params.EntityType, params.EntityID, params.Action, err)
	}
	return nil
}

// BuildInsertParams normalizes, redacts, diffs, and converts an Entry into sqlc
// InsertAuditLogParams. Exported for unit testing and inspection.
func BuildInsertParams(ctx context.Context, entry Entry) (db.InsertAuditLogParams, error) {
	entityType := truncateUTF8(strings.TrimSpace(entry.EntityType), maxEntityTypeBytes)
	entityID := truncateUTF8(strings.TrimSpace(entry.EntityID), maxEntityIDBytes)
	action := truncateUTF8(strings.TrimSpace(entry.Action), maxActionBytes)
	if entityType == "" || entityID == "" || action == "" {
		return db.InsertAuditLogParams{}, errors.New("audit: entity_type, entity_id, and action are required")
	}

	actorID := sql.NullInt64{}
	if entry.ActorUserID != nil && *entry.ActorUserID != 0 {
		actorID = sql.NullInt64{Int64: *entry.ActorUserID, Valid: true}
	} else if uid, ok := observability.UserIDFromContext(ctx); ok {
		actorID = sql.NullInt64{Int64: uid, Valid: true}
	}

	actorUsername := strings.TrimSpace(entry.ActorUsername)
	if actorUsername == "" {
		actorUsername = strings.TrimSpace(observability.UsernameFromContext(ctx))
	}
	actorUsername = truncateUTF8(actorUsername, maxActorUsernameBytes)

	actorRole := strings.TrimSpace(entry.ActorRole)
	if actorRole == "" {
		actorRole = strings.TrimSpace(observability.UserRoleFromContext(ctx))
	}
	actorRole = truncateUTF8(actorRole, maxActorRoleBytes)

	var branchID *uint64
	if entry.BranchID != nil && *entry.BranchID != 0 {
		v := *entry.BranchID
		branchID = &v
	} else if bid, ok := observability.BranchIDFromContext(ctx); ok {
		v := bid
		branchID = &v
	}

	var storeID *uint64
	if entry.StoreID != nil && *entry.StoreID != 0 {
		v := *entry.StoreID
		storeID = &v
	} else if sid, ok := observability.StoreIDFromContext(ctx); ok {
		v := sid
		storeID = &v
	}

	posID := optionalTruncatedString(entry.PosID, maxPosIDBytes)

	requestID := strings.TrimSpace(entry.RequestID)
	if requestID == "" {
		requestID = strings.TrimSpace(observability.RequestIDFromContext(ctx))
	}
	reqIDPtr := optionalTruncatedString(requestID, maxRequestIDBytes)

	traceIDStr := strings.ToLower(strings.TrimSpace(entry.TraceID))
	if traceIDStr == "" {
		traceIDStr = strings.ToLower(strings.TrimSpace(observability.TraceIDFromContext(ctx)))
	}
	traceID := sql.NullString{}
	if isValidTraceID(traceIDStr) {
		traceID = sql.NullString{String: traceIDStr, Valid: true}
	}

	reason := optionalTruncatedString(observability.RedactString(entry.Reason), maxReasonBytes)

	sanitizedOld, err := normalizeAndSanitize(entry.OldValues)
	if err != nil {
		return db.InsertAuditLogParams{}, fmt.Errorf("audit: sanitize old_values: %w", err)
	}
	sanitizedNew, err := normalizeAndSanitize(entry.NewValues)
	if err != nil {
		return db.InsertAuditLogParams{}, fmt.Errorf("audit: sanitize new_values: %w", err)
	}

	changedFields := sanitizeChangedFields(entry.ChangedFields)
	if len(changedFields) == 0 {
		changedFields = ComputeChangedFields(sanitizedOld, sanitizedNew)
	}

	oldRaw, err := marshalNullableJSON(sanitizedOld)
	if err != nil {
		return db.InsertAuditLogParams{}, fmt.Errorf("audit: marshal old_values: %w", err)
	}
	newRaw, err := marshalNullableJSON(sanitizedNew)
	if err != nil {
		return db.InsertAuditLogParams{}, fmt.Errorf("audit: marshal new_values: %w", err)
	}
	var changedRaw sql.NullString
	if len(changedFields) > 0 {
		changedRaw, err = marshalNullableJSON(changedFields)
		if err != nil {
			return db.InsertAuditLogParams{}, fmt.Errorf("audit: marshal changed_fields: %w", err)
		}
	}

	return db.InsertAuditLogParams{
		ActorUserID:   actorID,
		ActorUsername: actorUsername,
		ActorRole:     actorRole,
		BranchID:      branchID,
		StoreID:       storeID,
		PosID:         posID,
		EntityType:    entityType,
		EntityID:      entityID,
		Action:        action,
		OldValues:     oldRaw,
		NewValues:     newRaw,
		ChangedFields: changedRaw,
		Reason:        reason,
		RequestID:     reqIDPtr,
		TraceID:       traceID,
	}, nil
}

// ComputeChangedFields returns a sorted list of keys that differ between oldVal and newVal.
// Nested objects produce dot-delimited paths (e.g. "address.city").
func ComputeChangedFields(oldVal, newVal any) []string {
	var diff []string
	diffValues("", oldVal, newVal, &diff)
	if len(diff) == 0 {
		return nil
	}
	sort.Strings(diff)
	return uniqueSorted(diff)
}

func diffValues(prefix string, oldVal, newVal any, out *[]string) {
	oldMap, oldIsMap := oldVal.(map[string]any)
	newMap, newIsMap := newVal.(map[string]any)

	switch {
	case oldIsMap && newIsMap:
		keys := unionKeys(oldMap, newMap)
		for _, k := range keys {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			ov, hasOld := oldMap[k]
			nv, hasNew := newMap[k]
			if !hasOld {
				*out = append(*out, path)
				continue
			}
			if !hasNew {
				*out = append(*out, path)
				continue
			}
			if _, ok1 := ov.(map[string]any); ok1 {
				if _, ok2 := nv.(map[string]any); ok2 {
					diffValues(path, ov, nv, out)
					continue
				}
			}
			if !reflect.DeepEqual(ov, nv) {
				*out = append(*out, path)
			}
		}
	case oldVal == nil && newIsMap:
		for k := range newMap {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			*out = append(*out, path)
		}
	case oldIsMap && newVal == nil:
		for k := range oldMap {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			*out = append(*out, path)
		}
	default:
		if prefix != "" && !reflect.DeepEqual(oldVal, newVal) {
			*out = append(*out, prefix)
		}
	}
}

func unionKeys(a, b map[string]any) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func normalizeAndSanitize(v any) (any, error) {
	if isNilValue(v) {
		return nil, nil
	}
	// Round-trip through JSON so Go structs, decimal.Decimal, pointers, etc. become
	// uniform map[string]any / []any / primitives before recursive redaction and diffing.
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	return observability.StripSensitive(generic), nil
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func marshalNullableJSON(v any) (sql.NullString, error) {
	if v == nil {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return sql.NullString{}, err
	}
	if len(b) == 0 || string(b) == "null" {
		return sql.NullString{}, nil
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func sanitizeChangedFields(fields []string) []string {
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		segments := strings.Split(f, ".")
		sensitive := false
		for _, seg := range segments {
			if observability.IsSensitiveKey(seg) {
				sensitive = true
				break
			}
		}
		if !sensitive {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return uniqueSorted(out)
}

func uniqueSorted(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

func isValidTraceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	allZero := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
		if c != '0' {
			allZero = false
		}
	}
	return !allZero
}

func optionalTruncatedString(raw string, maxBytes int) *string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	s = truncateUTF8(s, maxBytes)
	return &s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
