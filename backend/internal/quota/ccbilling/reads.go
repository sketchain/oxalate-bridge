package ccbilling

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The functions below read what the estimator persisted, so any replica can
// answer admin reads without a refreshed manager of its own.

// ReadEstimate returns an account's latest stored estimate; ok is false
// before the estimator stored one.
func ReadEstimate(ctx context.Context, db *sql.DB, accountID string) (AccountQuota, time.Time, bool, error) {
	var detail []byte
	var at time.Time
	err := db.QueryRowContext(ctx, `SELECT detail, estimated_at FROM quota_estimates WHERE account_id = $1::uuid`, accountID).Scan(&detail, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return AccountQuota{}, time.Time{}, false, nil
	}
	if err != nil {
		return AccountQuota{}, time.Time{}, false, fmt.Errorf("Read estimate: %w", err)
	}
	var quota AccountQuota
	if err := json.Unmarshal(detail, &quota); err != nil {
		return AccountQuota{}, time.Time{}, false, fmt.Errorf("Decode estimate: %w", err)
	}
	return quota, at, true, nil
}

// ReadTrend returns an account's stored daily k trend since a day
// (YYYY-MM-DD), oldest first.
func ReadTrend(ctx context.Context, db *sql.DB, accountID, since string) ([]TrendDay, error) {
	rows, err := db.QueryContext(ctx, `SELECT to_char(day, 'YYYY-MM-DD'), gain_5h, gain_7d, k, segments, excluded_segments, cost_usd, gain
		FROM quota_k_trend_daily WHERE account_id = $1::uuid AND day >= $2::date ORDER BY day`, accountID, since)
	if err != nil {
		return nil, fmt.Errorf("Read daily trend: %w", err)
	}
	defer rows.Close()
	days := []TrendDay{}
	for rows.Next() {
		var day TrendDay
		if err := rows.Scan(&day.Day, &day.Gain5h, &day.Gain7d, &day.K, &day.Segments, &day.ExcludedSegments, &day.CostUSD, &day.Gain); err != nil {
			return nil, fmt.Errorf("Read daily trend: %w", err)
		}
		days = append(days, day)
	}
	return days, rows.Err()
}

// StoredWeights is the stored model weight estimate, pooled over every
// account.
type StoredWeights struct {
	Enabled   bool              `json:"enabled"`
	Basis     string            `json:"basis"`
	Effective []EffectiveWeight `json:"effective"`
	Estimate  WeightEstimate    `json:"estimate"`
	Models    []ModelUsage      `json:"models"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// ReadWeights returns the stored model weights; ok is false before the
// estimator stored any.
func ReadWeights(ctx context.Context, db *sql.DB) (StoredWeights, bool, error) {
	var out StoredWeights
	var effective, estimate, models []byte
	err := db.QueryRowContext(ctx, `SELECT enabled, basis, effective, estimate, models, updated_at FROM quota_model_weights WHERE id`).
		Scan(&out.Enabled, &out.Basis, &effective, &estimate, &models, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredWeights{Effective: []EffectiveWeight{}, Estimate: WeightEstimate{Items: []ItemEstimate{}}, Models: []ModelUsage{}}, false, nil
	}
	if err != nil {
		return StoredWeights{}, false, fmt.Errorf("Read model weights: %w", err)
	}
	for _, part := range []struct {
		raw []byte
		out any
	}{{effective, &out.Effective}, {estimate, &out.Estimate}, {models, &out.Models}} {
		if err := json.Unmarshal(part.raw, part.out); err != nil {
			return StoredWeights{}, false, fmt.Errorf("Decode model weights: %w", err)
		}
	}
	return out, true, nil
}

// ReadCalibrations lists every calibration, newest first.
func ReadCalibrations(ctx context.Context, db *sql.DB) ([]Calibration, error) {
	return loadCalibrations(ctx, db)
}
