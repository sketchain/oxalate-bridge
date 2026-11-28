package ccbilling

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sketchain/oxalate-bridge/backend/internal/pricing"
)

// The estimate tables (quota_*) live in the bridge's schema (migration
// 00007). An account is identified by its bridge account id, which the
// estimator calls its auth index. The cost history is request_logs; the
// utilization history is quota_reports / quota_report_windows. Event times
// are stored as Unix nanoseconds, so a rebuilt estimate sees exactly the
// instants the live one did.

func nanos(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UTC().UnixNano()
}

func timeAt(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.Unix(0, value).UTC()
}

func transact(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("Begin estimate transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("Commit estimate transaction: %w", err)
	}
	return nil
}

func loadStream(ctx context.Context, db *sql.DB, authIndex string) (StreamState, error) {
	var raw []byte
	switch err := db.QueryRowContext(ctx, `SELECT state FROM quota_streams WHERE account_id = $1`, authIndex).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		return StreamState{}, nil
	case err != nil:
		return StreamState{}, fmt.Errorf("Read estimate stream: %w", err)
	}
	var state StreamState
	if err := json.Unmarshal(raw, &state); err != nil {
		return StreamState{}, fmt.Errorf("Read estimate stream: %w", err)
	}
	return state, nil
}

func loadSegments(ctx context.Context, db *sql.DB, authIndex string, since time.Time) ([]Segment, error) {
	rows, err := db.QueryContext(ctx, `SELECT block_ns, at_ns, cost_usd, gain, models FROM quota_segments
		WHERE account_id = $1 AND at_ns >= $2 ORDER BY at_ns, id`, authIndex, nanos(since))
	if err != nil {
		return nil, fmt.Errorf("Read segments: %w", err)
	}
	defer rows.Close()
	var segments []Segment
	for rows.Next() {
		var block, at int64
		var models []byte
		var segment Segment
		if err := rows.Scan(&block, &at, &segment.CostUSD, &segment.Gain, &models); err != nil {
			return nil, fmt.Errorf("Read segments: %w", err)
		}
		segment.Block, segment.At = timeAt(block), timeAt(at)
		if len(models) > 0 {
			if err := json.Unmarshal(models, &segment.Models); err != nil {
				return nil, fmt.Errorf("Read segment models: %w", err)
			}
			if len(segment.Models) == 0 {
				segment.Models = nil
			}
		}
		segments = append(segments, segment)
	}
	return segments, rows.Err()
}

// commitAdvance stores an account's new segments with the stream position
// that produced them, so a failure retries the same data.
func commitAdvance(ctx context.Context, db *sql.DB, authIndex string, state StreamState, segments []Segment, buckets []KBucket) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return transact(ctx, db, func(tx *sql.Tx) error {
		for _, segment := range segments {
			var models any
			if len(segment.Models) > 0 {
				encoded, err := json.Marshal(segment.Models)
				if err != nil {
					return err
				}
				models = string(encoded)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO quota_segments (account_id, block_ns, at_ns, cost_usd, gain, models)
				VALUES ($1, $2, $3, $4, $5, $6)`, authIndex, nanos(segment.Block), nanos(segment.At), segment.CostUSD, segment.Gain, models); err != nil {
				return fmt.Errorf("Save segments: %w", err)
			}
		}
		for _, bucket := range buckets {
			if _, err := tx.ExecContext(ctx, `INSERT INTO quota_k_buckets (account_id, bucket_ns, gain_5h, gain_7d) VALUES ($1, $2, $3, $4)
				ON CONFLICT (account_id, bucket_ns) DO UPDATE
				SET gain_5h = quota_k_buckets.gain_5h + excluded.gain_5h, gain_7d = quota_k_buckets.gain_7d + excluded.gain_7d`,
				authIndex, nanos(bucket.At), bucket.Gain5h, bucket.Gain7d); err != nil {
				return fmt.Errorf("Save k evidence: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO quota_streams (account_id, state, updated_at) VALUES ($1, $2, now())
			ON CONFLICT (account_id) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at`,
			authIndex, string(raw)); err != nil {
			return fmt.Errorf("Save estimate stream: %w", err)
		}
		return nil
	})
}

func pruneSegments(ctx context.Context, db *sql.DB, before time.Time) error {
	return transact(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM quota_segments WHERE at_ns < $1`, nanos(before)); err != nil {
			return fmt.Errorf("Prune segments: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM quota_k_buckets WHERE bucket_ns < $1`, nanos(before)); err != nil {
			return fmt.Errorf("Prune k evidence: %w", err)
		}
		return nil
	})
}

func loadKBuckets(ctx context.Context, db *sql.DB, authIndex string, since time.Time) ([]KBucket, error) {
	rows, err := db.QueryContext(ctx, `SELECT bucket_ns, gain_5h, gain_7d FROM quota_k_buckets
		WHERE account_id = $1 AND bucket_ns >= $2 ORDER BY bucket_ns`, authIndex, nanos(since))
	if err != nil {
		return nil, fmt.Errorf("Read k evidence: %w", err)
	}
	defer rows.Close()
	var buckets []KBucket
	for rows.Next() {
		var at int64
		var bucket KBucket
		if err := rows.Scan(&at, &bucket.Gain5h, &bucket.Gain7d); err != nil {
			return nil, fmt.Errorf("Read k evidence: %w", err)
		}
		bucket.At = timeAt(at)
		buckets = append(buckets, bucket)
	}
	return buckets, rows.Err()
}

// resetStreams forgets every account's segments, k evidence and stream
// positions, so the next refresh rebuilds them from the retained request
// history.
func resetStreams(ctx context.Context, db *sql.DB) error {
	return transact(ctx, db, func(tx *sql.Tx) error {
		for _, table := range []string{"quota_segments", "quota_streams", "quota_k_buckets", "quota_blocks"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table); err != nil {
				return fmt.Errorf("Reset segments: %w", err)
			}
		}
		return nil
	})
}

// knownAccounts lists the bridge's live accounts.
func knownAccounts(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id::text FROM accounts WHERE deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("Read accounts: %w", err)
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var index string
		if err := rows.Scan(&index); err != nil {
			return nil, fmt.Errorf("Read accounts: %w", err)
		}
		result = append(result, index)
	}
	return result, rows.Err()
}

// firstReport is the time of an account's earliest main window report.
func firstReport(ctx context.Context, db *sql.DB, authIndex string) (time.Time, bool, error) {
	var first sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT min(at_ns) FROM quota_report_windows WHERE account_id = $1`,
		authIndex).Scan(&first); err != nil {
		return time.Time{}, false, fmt.Errorf("Read quota reports: %w", err)
	}
	if !first.Valid {
		return time.Time{}, false, nil
	}
	return timeAt(first.Int64), true, nil
}

// readObservations returns an account's main window reports made after from
// and no later than to, one per request, oldest first.
func readObservations(ctx context.Context, db *sql.DB, authIndex string, from, to time.Time) ([]Observation, error) {
	rows, err := db.QueryContext(ctx, `SELECT report_id, at_ns, seconds, used_percent, reset_ns
		FROM quota_report_windows
		WHERE account_id = $1 AND limit_key = $2 AND seconds IN ($3, $4)
		AND at_ns > $5 AND at_ns <= $6
		ORDER BY at_ns, report_id`,
		authIndex, mainLimitKey, int64(FiveHours/time.Second), int64(Week/time.Second), nanos(from), nanos(to))
	if err != nil {
		return nil, fmt.Errorf("Read quota reports: %w", err)
	}
	defer rows.Close()
	var observations []Observation
	lastID := int64(-1)
	for rows.Next() {
		var id, at, seconds, resetAt int64
		var used float64
		if err := rows.Scan(&id, &at, &seconds, &used, &resetAt); err != nil {
			return nil, fmt.Errorf("Read quota reports: %w", err)
		}
		if id != lastID || len(observations) == 0 {
			observations = append(observations, Observation{At: timeAt(at)})
			lastID = id
		}
		obs := &observations[len(observations)-1]
		if seconds == int64(FiveHours/time.Second) {
			obs.Has5h, obs.Used5h, obs.Reset5h = true, used, timeAt(resetAt)
		} else {
			obs.Has7d, obs.Used7d, obs.Reset7d = true, used, timeAt(resetAt)
		}
	}
	return observations, rows.Err()
}

// maxRequestDuration bounds how long before its completion a request began.
const maxRequestDuration = 2 * time.Hour

// readCosts returns the costs, in USD, of an account's requests completed
// after from and no later than to. Requests whose cost stays out of the
// segments are marked with the reason; each request is judged by its own
// record only. A request starts at request_logs.created_at and completes
// latency_ms later; a 200 without usage (usage_missing) has an estimated
// cost, so it counts as unknown.
func readCosts(ctx context.Context, db *sql.DB, authIndex string, from, to time.Time) ([]CostEvent, error) {
	rows, err := db.QueryContext(ctx, `SELECT requested_ns, completed_ns, cost_usd, model, priced, accounting FROM (
		SELECT (extract(epoch FROM created_at) * 1e9)::bigint AS requested_ns,
		       (extract(epoch FROM created_at + make_interval(secs => latency_ms / 1000.0)) * 1e9)::bigint AS completed_ns,
		       upstream_cost_micro / 1e6::double precision AS cost_usd, model,
		       NOT unpriced AS priced, CASE WHEN usage_missing THEN 'missing' ELSE accounting END AS accounting,
		       created_at, request_id
		FROM request_logs
		WHERE account_id = $1 AND created_at > $2 AND created_at <= $3 AND endpoint <> '/v1/messages/count_tokens'
	) r WHERE completed_ns > $4 AND completed_ns <= $5
		ORDER BY requested_ns, created_at, request_id`, authIndex, from.Add(-maxRequestDuration).UTC(), to.UTC(), nanos(from), nanos(to))
	if err != nil {
		return nil, fmt.Errorf("Read request costs: %w", err)
	}
	defer rows.Close()
	var costs []CostEvent
	for rows.Next() {
		var at, completed int64
		var cost float64
		var model, accounting string
		var priced bool
		if err := rows.Scan(&at, &completed, &cost, &model, &priced, &accounting); err != nil {
			return nil, fmt.Errorf("Read request costs: %w", err)
		}
		event := CostEvent{At: timeAt(completed), USD: cost, Model: NormalizeModel(model)}
		if !costKnown(priced, accounting) {
			event.Excluded, event.Unpriced = ExcludedUnpriced, !priced
		}
		costs = append(costs, event)
	}
	return costs, rows.Err()
}

// costKnown reports whether a request's recorded cost is its real cost:
// its usage is complete and its model priced, or it reported no usage at
// all, which costs nothing whatever the model.
func costKnown(priced bool, accounting string) bool {
	switch accounting {
	case pricing.QualityNone:
		return true
	case pricing.QualityComplete:
		return priced
	}
	return false
}

// NormalizeModel is the form model names are compared in.
func NormalizeModel(model string) string { return strings.ToLower(strings.TrimSpace(model)) }

func segmentStats(ctx context.Context, db *sql.DB) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM quota_segments`).Scan(&count)
	return count, err
}
