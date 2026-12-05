-- +goose Up
-- Add actor (created_by, updated_by) and timestamp (created_at, updated_at) columns across
-- core ERP domain tables so every record tracks who created and last modified it.
-- Columns are appended without AFTER so sqlc's SELECT * expansion matches MySQL's column order.

ALTER TABLE bill
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL,
  ADD COLUMN created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;

ALTER TABLE credit_note
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL;

ALTER TABLE purchase_bill
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL,
  ADD COLUMN created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;

ALTER TABLE cash_voucher
  ADD COLUMN updated_by INT NULL;

ALTER TABLE product
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL,
  ADD COLUMN created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;

ALTER TABLE client
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL;

ALTER TABLE supplier
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL;

ALTER TABLE store
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL;

ALTER TABLE branches
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL;

ALTER TABLE branch_zatca_config
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL,
  ADD COLUMN created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;

ALTER TABLE company
  ADD COLUMN updated_by INT NULL,
  ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP;

ALTER TABLE orders
  ADD COLUMN updated_by INT NULL;

ALTER TABLE user
  ADD COLUMN created_by INT NULL,
  ADD COLUMN updated_by INT NULL;

-- +goose Down
ALTER TABLE user
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE orders
  DROP COLUMN updated_by;

ALTER TABLE company
  DROP COLUMN updated_at,
  DROP COLUMN updated_by;

ALTER TABLE branch_zatca_config
  DROP COLUMN updated_at,
  DROP COLUMN created_at,
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE branches
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE store
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE supplier
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE client
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE product
  DROP COLUMN updated_at,
  DROP COLUMN created_at,
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE cash_voucher
  DROP COLUMN updated_by;

ALTER TABLE purchase_bill
  DROP COLUMN updated_at,
  DROP COLUMN created_at,
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE credit_note
  DROP COLUMN updated_by,
  DROP COLUMN created_by;

ALTER TABLE bill
  DROP COLUMN updated_at,
  DROP COLUMN created_at,
  DROP COLUMN updated_by,
  DROP COLUMN created_by;
