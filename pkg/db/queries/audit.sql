-- Append-only per-tenant business audit trail (Issue #136).
-- Only INSERT and read-only SELECT queries are defined for audit_logs.

-- name: InsertAuditLog :execresult
INSERT INTO audit_logs (
  actor_user_id,
  actor_username,
  actor_role,
  branch_id,
  store_id,
  pos_id,
  entity_type,
  entity_id,
  action,
  old_values,
  new_values,
  changed_fields,
  reason,
  request_id,
  trace_id
) VALUES (
  sqlc.narg('actor_user_id'),
  sqlc.arg('actor_username'),
  sqlc.arg('actor_role'),
  sqlc.narg('branch_id'),
  sqlc.narg('store_id'),
  sqlc.narg('pos_id'),
  sqlc.arg('entity_type'),
  sqlc.arg('entity_id'),
  sqlc.arg('action'),
  sqlc.narg('old_values'),
  sqlc.narg('new_values'),
  sqlc.narg('changed_fields'),
  sqlc.narg('reason'),
  sqlc.narg('request_id'),
  sqlc.narg('trace_id')
);

-- name: ListAuditLogs :many
SELECT
  id,
  occurred_at,
  actor_user_id,
  actor_username,
  actor_role,
  branch_id,
  store_id,
  pos_id,
  entity_type,
  entity_id,
  action,
  old_values,
  new_values,
  changed_fields,
  reason,
  request_id,
  trace_id
FROM audit_logs
WHERE (sqlc.narg('entity_type') IS NULL OR entity_type = sqlc.narg('entity_type'))
  AND (sqlc.narg('entity_id') IS NULL OR entity_id = sqlc.narg('entity_id'))
  AND (sqlc.narg('actor_user_id') IS NULL OR actor_user_id = sqlc.narg('actor_user_id'))
  AND (sqlc.narg('action') IS NULL OR action = sqlc.narg('action'))
  AND (sqlc.narg('branch_id') IS NULL OR branch_id = sqlc.narg('branch_id'))
  AND (sqlc.narg('from_time') IS NULL OR occurred_at >= sqlc.narg('from_time'))
  AND (sqlc.narg('to_time') IS NULL OR occurred_at <= sqlc.narg('to_time'))
  AND (sqlc.narg('trace_id') IS NULL OR trace_id = sqlc.narg('trace_id'))
  AND (sqlc.narg('before_id') IS NULL OR id < sqlc.narg('before_id'))
ORDER BY id DESC
LIMIT ?;
