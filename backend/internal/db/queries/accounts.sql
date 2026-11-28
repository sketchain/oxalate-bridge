-- name: CreateAccount :one
INSERT INTO accounts (id, name, base_url, cpa_key_enc, management_key_enc, enabled, watermark_5h_percent, max_concurrency, note,
                      tier, auth_index, manual_k, exposed_models, probe_model, probe_interval_seconds)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
RETURNING *;

-- name: GetAccount :one
SELECT * FROM accounts WHERE id = $1 AND deleted_at IS NULL;

-- name: ListAccounts :many
SELECT * FROM accounts WHERE deleted_at IS NULL ORDER BY created_at, id;

-- name: UpdateAccount :one
UPDATE accounts SET name = $2, base_url = $3, cpa_key_enc = $4, management_key_enc = $5, enabled = $6, watermark_5h_percent = $7,
                    max_concurrency = $8, note = $9, tier = $10, auth_index = $11, manual_k = $12, exposed_models = $13,
                    probe_model = $14, probe_interval_seconds = $15,
                    error_status = false, error_reason = '', error_at = NULL, updated_at = now()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: SetAccountEnabled :one
UPDATE accounts SET enabled = $2, error_status = CASE WHEN $2 THEN false ELSE error_status END,
                    error_reason = CASE WHEN $2 THEN '' ELSE error_reason END, updated_at = now()
WHERE id = $1 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteAccount :exec
UPDATE accounts SET deleted_at = now(), enabled = false, updated_at = now() WHERE id = $1 AND deleted_at IS NULL;

-- name: SetAccountError :exec
UPDATE accounts SET error_status = true, error_reason = $2, error_at = now(), updated_at = now() WHERE id = $1;

-- name: ClearAccountError :exec
UPDATE accounts SET error_status = false, error_reason = '', error_at = NULL, updated_at = now() WHERE id = $1;

-- name: SetAccountAuthIndex :exec
-- Filled from the CPA management API when the admin left it empty.
UPDATE accounts SET auth_index = $2, updated_at = now() WHERE id = $1 AND auth_index = '' AND deleted_at IS NULL;

-- name: LockAccountForUpdate :one
-- Serializes deleting an account against binding subscriptions to it.
SELECT id FROM accounts WHERE id = $1 AND deleted_at IS NULL FOR UPDATE;

-- name: LockAccountForShare :one
-- Taken by subscription binds inside their transaction: fails once the
-- account is deleted, and blocks a concurrent delete until the bind commits.
SELECT id FROM accounts WHERE id = $1 AND deleted_at IS NULL FOR SHARE;
