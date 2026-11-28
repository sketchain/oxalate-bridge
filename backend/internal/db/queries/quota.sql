-- name: InsertQuotaReport :one
INSERT INTO quota_reports (account_id, request_id, at_ns, status) VALUES ($1, $2, $3, $4) RETURNING id;

-- name: InsertQuotaReportWindow :exec
INSERT INTO quota_report_windows (report_id, account_id, limit_key, seconds, at_ns, used_percent, reset_ns)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (report_id, limit_key, seconds) DO NOTHING;

-- name: GetQuotaEstimate :one
SELECT * FROM quota_estimates WHERE account_id = $1;

-- name: ListQuotaEstimateK :many
-- k of every estimate (account list).
SELECT account_id, k FROM quota_estimates;

-- name: ListQuotaKTrend :many
SELECT day, gain_5h, gain_7d, k, segments, excluded_segments, cost_usd, gain, updated_at
FROM quota_k_trend_daily
WHERE account_id = $1 AND day >= sqlc.arg('since')::date
ORDER BY day;

-- name: CountQuotaWindowPoints :one
SELECT count(*)::bigint FROM quota_report_windows
WHERE account_id = $1 AND limit_key = 'unified' AND seconds = sqlc.arg('seconds')::bigint
  AND at_ns >= sqlc.arg('from_ns')::bigint AND at_ns < sqlc.arg('to_ns')::bigint;

-- name: ListQuotaWindowPoints :many
SELECT at_ns, used_percent, reset_ns FROM quota_report_windows
WHERE account_id = $1 AND limit_key = 'unified' AND seconds = sqlc.arg('seconds')::bigint
  AND at_ns >= sqlc.arg('from_ns')::bigint AND at_ns < sqlc.arg('to_ns')::bigint
ORDER BY at_ns, report_id;

-- name: ListQuotaWindowPointsBucketed :many
-- The last point of each equal-width bucket of [from_ns, to_ns).
SELECT at_ns, used_percent, reset_ns FROM (
    SELECT DISTINCT ON ((at_ns - sqlc.arg('from_ns')::bigint) / sqlc.arg('width_ns')::bigint)
           at_ns, used_percent, reset_ns, report_id
    FROM quota_report_windows
    WHERE account_id = $1 AND limit_key = 'unified' AND seconds = sqlc.arg('seconds')::bigint
      AND at_ns >= sqlc.arg('from_ns')::bigint AND at_ns < sqlc.arg('to_ns')::bigint
    ORDER BY (at_ns - sqlc.arg('from_ns')::bigint) / sqlc.arg('width_ns')::bigint, at_ns DESC, report_id DESC
) last_points
ORDER BY at_ns, report_id;

-- name: GetQuotaModelWeights :one
SELECT * FROM quota_model_weights WHERE id;

-- name: ListQuotaCalibrations :many
SELECT * FROM quota_calibrations ORDER BY started_ns DESC, id DESC LIMIT 200;

-- name: InsertManagementKeyUse :exec
INSERT INTO management_key_uses (id, account_id, method, path, reason, status_code, error, operator_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: ListManagementKeyUses :many
SELECT * FROM management_key_uses WHERE account_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2;

-- name: InsertAccountProbe :exec
INSERT INTO account_probes (id, account_id, model, trigger, ok, status_code, error, latency_ms, released)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: ListAccountProbes :many
SELECT * FROM account_probes WHERE account_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2;

-- name: PruneManagementKeyUses :exec
DELETE FROM management_key_uses WHERE created_at < $1;

-- name: PruneAccountProbes :exec
DELETE FROM account_probes WHERE created_at < $1;
