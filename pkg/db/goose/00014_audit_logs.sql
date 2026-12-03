-- +goose Up
-- Append-only per-tenant ERP business audit trail (Odoo-style mutation history).
-- Written inside the mutating DB transaction whenever a transaction is active so
-- rolled-back business mutations never leave orphan audit records.
CREATE TABLE IF NOT EXISTS audit_logs (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  occurred_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  actor_user_id BIGINT NULL,
  actor_username VARCHAR(255) NOT NULL DEFAULT '',
  actor_role VARCHAR(64) NOT NULL DEFAULT '',
  branch_id BIGINT UNSIGNED NULL,
  store_id BIGINT UNSIGNED NULL,
  pos_id VARCHAR(64) NULL,
  entity_type VARCHAR(64) NOT NULL,
  entity_id VARCHAR(128) NOT NULL,
  action VARCHAR(64) NOT NULL,
  old_values JSON NULL,
  new_values JSON NULL,
  changed_fields JSON NULL,
  reason VARCHAR(512) NULL,
  request_id VARCHAR(64) NULL,
  trace_id CHAR(32) NULL,
  KEY idx_audit_entity_time (entity_type, entity_id, occurred_at),
  KEY idx_audit_actor_time (actor_user_id, occurred_at),
  KEY idx_audit_time (occurred_at),
  KEY idx_audit_trace (trace_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- +goose Down
DROP TABLE IF EXISTS audit_logs;
