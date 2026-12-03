-- +goose Up
-- Carry originating trace and actor correlation metadata on outbox events so async JetStream
-- publishing preserves distributed trace continuity into downstream consumers (e.g. zatca-daemon).
-- Columns are appended so sqlc's SELECT * expansion matches MySQL's column order.
ALTER TABLE outbox
  ADD COLUMN traceparent VARCHAR(128) NULL,
  ADD COLUMN request_id VARCHAR(64) NULL,
  ADD COLUMN actor_user_id BIGINT NULL;

-- +goose Down
ALTER TABLE outbox
  DROP COLUMN actor_user_id,
  DROP COLUMN request_id,
  DROP COLUMN traceparent;
