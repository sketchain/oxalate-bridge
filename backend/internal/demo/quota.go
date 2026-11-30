package demo

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sketchain/oxalate-bridge/backend/internal/fakecpa"
)

// quotaHistory writes the unified-limit reports the seeded history requests
// would have carried (the live requests carried real ones from the fakes),
// then lets the local estimator fold them in, so the account pages show
// estimates and a k trend. Each report adds the request's cost to the 5-hour
// and weekly utilization of the account's demo profile; the windows reset on
// the profile's schedule, and the current windows end near what the fake
// reports now.
func (s *seeder) quotaHistory(ctx context.Context) error {
	bridge := pgx.Identifier{s.app.Cfg.Schema}.Sanitize()
	now := time.Now().UTC()
	for i, acc := range s.accounts {
		prof := fakecpa.DemoProfileFor(i + 1)
		rows, err := s.app.Pool.Query(ctx, `SELECT request_id, created_at + make_interval(secs => latency_ms / 1000.0), upstream_cost_micro
			FROM `+bridge+`.request_logs r
			WHERE account_id = $1 AND status_code = 200 AND endpoint = '/v1/messages'
			AND NOT EXISTS (SELECT 1 FROM `+bridge+`.quota_reports q WHERE q.request_id = r.request_id)
			ORDER BY 2`, acc)
		if err != nil {
			return err
		}
		type event struct {
			id   uuid.UUID
			at   time.Time
			cost float64
		}
		var events []event
		for rows.Next() {
			var e event
			var micro int64
			if err := rows.Scan(&e.id, &e.at, &micro); err != nil {
				rows.Close()
				return err
			}
			e.cost = float64(micro) / 1e6
			events = append(events, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		windows := []*demoWindow{
			newDemoWindow(18000, now.Add(prof.FiveReset), prof.FiveUsed, prof.FiveTotal),
			newDemoWindow(604800, now.Add(prof.WeekReset), prof.WeekUsed, prof.WeekTotal),
		}
		for _, w := range windows {
			for _, e := range events {
				w.plan(e.at, e.cost)
			}
		}
		batch := &pgx.Batch{}
		for _, e := range events {
			atNs := e.at.UnixNano()
			var values []string
			args := []any{acc, e.id, atNs}
			for _, w := range windows {
				used, reset := w.next(e.at, e.cost)
				args = append(args, w.seconds, used, reset.UnixNano())
				n := len(args)
				values = append(values, fmt.Sprintf("('unified', $%d::bigint, $%d::float8, $%d::bigint)", n-2, n-1, n))
			}
			batch.Queue(`WITH r AS (INSERT INTO `+bridge+`.quota_reports (account_id, request_id, at_ns, status)
				VALUES ($1, $2, $3, 'allowed') RETURNING id)
				INSERT INTO `+bridge+`.quota_report_windows (report_id, account_id, limit_key, seconds, at_ns, used_percent, reset_ns)
				SELECT r.id, $1, v.limit_key, v.seconds, $3, v.used, v.reset FROM r,
				(VALUES `+strings.Join(values, ", ")+`) AS v (limit_key, seconds, used, reset)`, args...)
		}
		// One report with what the fake reports now, so the open windows
		// always match the profile: whether the live requests reached this
		// account is up to the router, and the history may have no request
		// in the open 5-hour window.
		nowNs := now.UnixNano()
		batch.Queue(`WITH r AS (INSERT INTO `+bridge+`.quota_reports (account_id, request_id, at_ns, status)
			VALUES ($1, $2, $3, 'allowed') RETURNING id)
			INSERT INTO `+bridge+`.quota_report_windows (report_id, account_id, limit_key, seconds, at_ns, used_percent, reset_ns)
			SELECT r.id, $1, 'unified', v.seconds, $3, v.used, v.reset FROM r,
			(VALUES (18000::bigint, $4::float8, $5::bigint), (604800::bigint, $6::float8, $7::bigint)) AS v (seconds, used, reset)`,
			acc, uuid.New(), nowNs, prof.FiveUsed, windows[0].current.UnixNano(), prof.WeekUsed, windows[1].current.UnixNano())
		if batch.Len() > 0 {
			if err := s.app.Pool.SendBatch(ctx, batch).Close(); err != nil {
				return fmt.Errorf("write demo quota reports: %w", err)
			}
		}
	}
	if err := s.app.Quota.Rebuild(ctx, 60*time.Second); err != nil {
		return fmt.Errorf("rebuild estimates: %w", err)
	}
	return s.app.Jobs.RefreshQuota(ctx)
}

// demoWindow replays one window's utilization over a request history.
type demoWindow struct {
	seconds  int64
	period   time.Duration
	current  time.Time // reset of the window open now
	nowUsed  float64   // percent the fake reports now
	total    float64   // USD per full window
	inWindow float64   // percent the history adds to the window open now
	used     float64
	reset    time.Time
}

func newDemoWindow(seconds int64, current time.Time, nowUsed, total float64) *demoWindow {
	return &demoWindow{seconds: seconds, period: time.Duration(seconds) * time.Second, current: current.Truncate(time.Second),
		nowUsed: nowUsed, total: total}
}

// resetFor is the reset of the window holding t.
func (w *demoWindow) resetFor(t time.Time) time.Time {
	behind := w.current.Sub(t)
	if behind <= 0 {
		return w.current
	}
	n := int64(behind / w.period)
	return w.current.Add(-time.Duration(n) * w.period)
}

func (w *demoWindow) gain(cost float64) float64 {
	if w.total <= 0 {
		return 0
	}
	return cost / w.total * 100
}

// plan sums what the history adds to the window open now.
func (w *demoWindow) plan(t time.Time, cost float64) {
	if w.resetFor(t).Equal(w.current) {
		w.inWindow += w.gain(cost)
	}
}

// next is the utilization a response completed at t reports, rounded as
// Claude's headers are (a fraction with four decimals).
func (w *demoWindow) next(t time.Time, cost float64) (float64, time.Time) {
	reset := w.resetFor(t)
	if !reset.Equal(w.reset) {
		w.reset, w.used = reset, 0
		if reset.Equal(w.current) {
			// The window open now ends near what the fake reports.
			w.used = max(0, w.nowUsed-w.inWindow)
		}
	}
	w.used = min(100, w.used+w.gain(cost))
	return math.Round(w.used*100) / 100, reset
}

// signedOutAccount makes the last fake's credential need a new sign-in and
// checks it through the management API, so the panel shows an account the
// bridge took out of routing for a confirmed credential problem.
func (s *seeder) signedOutAccount(ctx context.Context) error {
	if s.o.Accounts < 4 || len(s.accounts) < 4 {
		return nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.fakeURL(s.o.Accounts)+"/_fake/credential",
		strings.NewReader(`{"status":"error","status_message":"refresh token revoked","requires_sign_in":true,
		"refresh_error":{"code":"invalid_grant","message":"refresh token revoked","http_status":400}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("set fake credential: %s", resp.Status)
	}
	return s.admin.call("POST", "/admin/accounts/"+s.accounts[len(s.accounts)-1].String()+"/credential-check", nil, nil)
}
