-- name: UpdateSupplier :execresult
UPDATE supplier SET name=?, address=?, phone_number=?, number=?, vat_number=?, bank_account=?, is_postpaid=?, credit_limit=?, payment_terms_days=?, preferred_payment_method=?, commercial_registration=?, short_address=?, email=?, updated_by=? WHERE id=? AND is_deleted = FALSE;

-- name: GetSupplier :one
SELECT * From supplier where is_deleted = FALSE and id = ?;

-- name: GetAllSupplier :many
SELECT * FROM supplier
WHERE is_deleted = FALSE
  AND (sqlc.narg('query_like') IS NULL
       OR name         LIKE sqlc.narg('query_like')
       OR phone_number LIKE sqlc.narg('query_like')
       OR vat_number   LIKE sqlc.narg('query_like'))
  AND (sqlc.narg('phone_prefix') IS NULL OR phone_number            LIKE sqlc.narg('phone_prefix'))
  AND (sqlc.narg('vat_prefix')   IS NULL OR vat_number              LIKE sqlc.narg('vat_prefix'))
  AND (sqlc.narg('cr_prefix')    IS NULL OR commercial_registration LIKE sqlc.narg('cr_prefix'))
  AND (sqlc.narg('cursor_id')    IS NULL OR id < sqlc.narg('cursor_id'))
ORDER BY id DESC
LIMIT ?;

-- name: SearchSuppliers :many
SELECT id, name, number as code FROM supplier
WHERE is_deleted = FALSE
  AND company_id = ?
  AND (sqlc.narg('query_like') IS NULL
       OR name LIKE sqlc.narg('query_like')
       OR number LIKE sqlc.narg('query_like'))
ORDER BY name ASC
LIMIT ?;

-- name: AddSupplier :execresult
INSERT INTO supplier (company_id, name, address, phone_number, number, vat_number, bank_account, is_postpaid, credit_limit, payment_terms_days, preferred_payment_method, commercial_registration, short_address, email, created_by, updated_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
