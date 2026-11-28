// Package quota runs the local quota estimator: it hosts the ccbilling
// manager on the bridge's PostgreSQL, keeps a single writer across replicas
// and turns the estimates into the routing snapshots.
package quota

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/sketchain/oxalate-bridge/backend/internal/cpa"
	"github.com/sketchain/oxalate-bridge/backend/internal/db/sqlc"
	"github.com/sketchain/oxalate-bridge/backend/internal/quota/ccbilling"
	"github.com/sketchain/oxalate-bridge/backend/internal/settings"
)

// lockKey is the advisory lock every estimator write holds, so only one
// replica writes the estimator tables at a time.
var lockKey = func() int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("oxalate-bridge/quota-estimator"))
	return int64(h.Sum64() >> 1)
}()

// host runs the manager's database calls under the advisory lock and
// detects writes by other replicas through quota_estimator_state.
type host struct {
	db     *sql.DB
	holder string
	log    *slog.Logger

	mu sync.Mutex
	// seen is the estimator state generation this replica last wrote or
	// read; another value means another replica wrote.
	seen       int64
	generation atomic.Uint64
}

func (h *host) WithDB(timeout time.Duration, fn func(ctx context.Context, db *sql.DB) error) error {
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := h.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("PostgreSQL is unavailable: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		return fmt.Errorf("wait for the estimator lock: %w", err)
	}
	defer func() {
		uctx, ucancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ucancel()
		_, _ = conn.ExecContext(uctx, `SELECT pg_advisory_unlock($1)`, lockKey)
	}()
	var current int64
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE((SELECT generation FROM quota_estimator_state WHERE id), 0)`).Scan(&current); err != nil {
		return fmt.Errorf("read estimator state: %w", err)
	}
	h.mu.Lock()
	if current != h.seen {
		// Another replica wrote since this one last did: the manager
		// reloads what it cached.
		h.seen = current
		h.generation.Add(1)
	}
	h.mu.Unlock()
	if err := fn(ctx, h.db); err != nil {
		return err
	}
	next := current + 1
	if _, err := conn.ExecContext(ctx, `INSERT INTO quota_estimator_state (id, generation, holder, updated_at) VALUES (true, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET generation = excluded.generation, holder = excluded.holder, updated_at = excluded.updated_at`,
		next, h.holder); err != nil {
		return fmt.Errorf("write estimator state: %w", err)
	}
	h.mu.Lock()
	h.seen = next
	h.mu.Unlock()
	return nil
}

func (h *host) DBGeneration() uint64 { return h.generation.Load() }
func (h *host) Now() time.Time       { return time.Now().UTC() }
func (h *host) Logf(format string, args ...any) {
	h.log.Info(fmt.Sprintf(format, args...), "component", "quota")
}

// Service owns the replica's estimator manager.
type Service struct {
	DB       *sql.DB
	Q        *sqlc.Queries
	R        *redis.Client
	Settings *settings.Store
	Log      *slog.Logger
	// QuotaKey names an account's snapshot key in Redis.
	QuotaKey func(uuid.UUID) string

	M *ccbilling.Manager

	cfgMu  sync.Mutex
	cfgKey string
}

// New returns a service whose manager writes as holder.
func New(db *sql.DB, q *sqlc.Queries, r *redis.Client, s *settings.Store, log *slog.Logger, holder string, quotaKey func(uuid.UUID) string) *Service {
	h := &host{db: db, holder: holder, log: log, seen: -1}
	m := ccbilling.NewManager(h)
	m.RefreshInterval = 0
	return &Service{DB: db, Q: q, R: r, Settings: s, Log: log, QuotaKey: quotaKey, M: m}
}

// KnownTier reports whether a tier is one of the configured tiers.
func KnownTier(tiers []ccbilling.Tier, tier string) bool {
	for _, t := range tiers {
		if t.ID == tier {
			return true
		}
	}
	return false
}

// Configure applies the global estimator settings and every account's tier
// and manual k when any of them changed.
func (s *Service) Configure(ctx context.Context) error {
	rows, err := s.Q.ListAccounts(ctx)
	if err != nil {
		return err
	}
	est, err := s.Settings.Get().QuotaEstimator.Estimator()
	if err != nil {
		return err
	}
	allowed := make([]string, 0, len(rows))
	for _, r := range rows {
		account := ccbilling.AccountSettings{ManualK: r.ManualK}
		if KnownTier(est.Tiers, r.Tier) {
			account.Tier = r.Tier
		}
		est.Accounts[r.ID.String()] = account
		allowed = append(allowed, r.ID.String())
	}
	raw, _ := json.Marshal(est)
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if string(raw) == s.cfgKey {
		return nil
	}
	if _, err := s.M.Configure(est, ccbilling.AccountSettings{}, allowed); err != nil {
		return err
	}
	s.cfgKey = string(raw)
	return nil
}

// Refresh configures the manager, folds new history into the estimates
// and returns every account's routing snapshot. Only the leader calls it.
func (s *Service) Refresh(ctx context.Context) (map[uuid.UUID]*cpa.Snapshot, error) {
	if err := s.Configure(ctx); err != nil {
		return nil, err
	}
	refreshErr := s.M.Refresh()
	now := time.Now().UTC()
	out := map[uuid.UUID]*cpa.Snapshot{}
	for _, q := range s.M.Quotas() {
		id, err := uuid.Parse(q.AuthIndex)
		if err != nil {
			continue
		}
		snap := s.load(ctx, id)
		snap.LastAttemptAt = now
		if refreshErr != nil {
			snap.LastError = refreshErr.Error()
			if snap.FailingSince.IsZero() {
				snap.FailingSince = now
			}
		} else {
			*snap = Snapshot(q, now, s.M.Loaded())
		}
		out[id] = snap
		raw, _ := json.Marshal(snap)
		if err := s.R.Set(ctx, s.QuotaKey(id), raw, 0).Err(); err != nil {
			s.Log.Warn("store snapshot", "account", id, "err", err)
		}
	}
	return out, refreshErr
}

func (s *Service) load(ctx context.Context, id uuid.UUID) *cpa.Snapshot {
	raw, err := s.R.Get(ctx, s.QuotaKey(id)).Bytes()
	if err != nil {
		return &cpa.Snapshot{}
	}
	var snap cpa.Snapshot
	if json.Unmarshal(raw, &snap) != nil {
		return &cpa.Snapshot{}
	}
	return &snap
}

// Snapshot is the routing snapshot of one estimated account.
func Snapshot(q ccbilling.AccountQuota, now time.Time, loaded bool) cpa.Snapshot {
	window := func(w ccbilling.WindowQuota) *cpa.Window {
		return &cpa.Window{UsedPercent: w.UsedPercent, ResetAt: w.ResetAt, TotalUSD: w.TotalUSD, RemainingUSD: w.RemainingUSD}
	}
	return cpa.Snapshot{FetchedAt: now, LastAttemptAt: now, DatabaseStatus: "available", EstimatesReady: loaded, Tier: q.Tier,
		HasData: true, Account: cpa.Account{AuthIndex: q.AuthIndex, Tier: q.Tier, State: q.State, SafetyFactor: q.SafetyFactor,
			ObservedAt: q.ObservedAt, K: q.K, FiveHour: window(q.FiveHour), Week: window(q.Week)}}
}

// Rebuild discards the segments and k evidence and rebuilds them from the
// retained history, working for at most budget now.
func (s *Service) Rebuild(ctx context.Context, budget time.Duration) error {
	if err := s.Configure(ctx); err != nil {
		return err
	}
	return s.M.Rebuild(budget)
}

// StartCalibration starts calibrating a model test item on an account.
func (s *Service) StartCalibration(ctx context.Context, itemID string, account uuid.UUID) (ccbilling.Calibration, error) {
	if err := s.Configure(ctx); err != nil {
		return ccbilling.Calibration{}, err
	}
	return s.M.StartCalibration(itemID, account.String())
}

// StopCalibration ends a running calibration.
func (s *Service) StopCalibration(ctx context.Context, id int64) error {
	if err := s.Configure(ctx); err != nil {
		return err
	}
	return s.M.StopCalibration(id)
}

// DeleteCalibration deletes a calibration and its result.
func (s *Service) DeleteCalibration(ctx context.Context, id int64) error {
	if err := s.Configure(ctx); err != nil {
		return err
	}
	return s.M.DeleteCalibration(id)
}
