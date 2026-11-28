package ccbilling

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	bdb "github.com/sketchain/oxalate-bridge/backend/internal/db"
)

// Test accounts: auth indexes are account UUIDs in the bridge.
const (
	a1    = "00000000-0000-4000-8000-0000000000a1"
	a2    = "00000000-0000-4000-8000-0000000000a2"
	a3    = "00000000-0000-4000-8000-0000000000a3"
	a7    = "00000000-0000-4000-8000-0000000000a7"
	a9    = "00000000-0000-4000-8000-0000000000a9"
	other = "00000000-0000-4000-8000-0000000000ff"
)

// openTestDB migrates a fresh bridge schema of its own and returns it with
// a default request_logs partition, so any timestamp can be inserted.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("BRIDGE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("BRIDGE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schema := "t_" + strings.ReplaceAll(uuid.NewString()[:12], "-", "")
	pool, err := bdb.Open(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if conn, err := pgx.Connect(ctx, dsn); err == nil {
			_, _ = conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			_ = conn.Close(ctx)
		}
	})
	if err := bdb.Migrate(ctx, pool, schema); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE request_logs_default PARTITION OF request_logs DEFAULT`); err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// insertAccount adds a live bridge account, which the manager discovers.
func insertAccount(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO accounts (id, name, base_url, cpa_key_enc, tier) VALUES ($1::uuid, $1::text, 'http://cpa', '\x00', 'max20x')`, id); err != nil {
		t.Fatal(err)
	}
}

// testUUID turns a counter into a UUID that sorts in counter order.
func testUUID(prefix byte, id int64) string {
	return fmt.Sprintf("%08x-0000-4000-8000-%012d", prefix, id)
}

// fakeHost serves a PostgreSQL schema of its own with the plugin's tables,
// counts every call and can fail WithDB to imitate an outage.
type fakeHost struct {
	db         *sql.DB
	now        time.Time
	calls      atomic.Int64
	dbErr      error
	generation atomic.Uint64
	nextID     atomic.Int64

	mu   sync.Mutex
	logs []string
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	db := openTestDB(t)
	return &fakeHost{db: db, now: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC)}
}

func (h *fakeHost) WithDB(timeout time.Duration, fn func(context.Context, *sql.DB) error) error {
	h.calls.Add(1)
	if h.dbErr != nil {
		return h.dbErr
	}
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return fn(ctx, h.db)
}

func (h *fakeHost) DBGeneration() uint64 { return h.generation.Load() }
func (h *fakeHost) Now() time.Time       { h.calls.Add(1); return h.now }
func (h *fakeHost) Logf(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, fmt.Sprintf(format, args...))
}

var errOffline = errors.New("PostgreSQL is unavailable")

// newTestManager returns a manager that refreshes on
// every request and processes any backlog at once.
func newTestManager(host *fakeHost) *Manager {
	manager := NewManager(host)
	manager.RefreshInterval = 0
	manager.ProcessBudget = time.Hour
	return manager
}

// configure applies settings, tracking the given accounts with the
// template's tier.
func configure(t *testing.T, manager *Manager, settings Settings, template AccountSettings, accounts ...string) {
	t.Helper()
	settings.Accounts = map[string]AccountSettings{}
	for _, index := range accounts {
		settings.Accounts[index] = template
	}
	if _, err := manager.Configure(settings, template, nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.Refresh(); err != nil {
		t.Fatal(err)
	}
}

// batch inserts rows into a table in multi-row statements.
type batch struct {
	t       *testing.T
	db      *sql.DB
	table   string
	columns []string
	rows    [][]any
	// before are flushed first, so rows they reference exist.
	before []*batch
}

func newBatch(t *testing.T, db *sql.DB, table string, columns ...string) *batch {
	return &batch{t: t, db: db, table: table, columns: columns}
}

func (b *batch) add(values ...any) {
	b.rows = append(b.rows, values)
	if len(b.rows) >= 500 {
		b.flush()
	}
}

func (b *batch) flush() {
	b.t.Helper()
	if len(b.rows) == 0 {
		return
	}
	for _, other := range b.before {
		other.flush()
	}
	var placeholders []string
	var args []any
	for _, row := range b.rows {
		var marks []string
		for _, value := range row {
			args = append(args, value)
			marks = append(marks, fmt.Sprintf("$%d", len(args)))
		}
		placeholders = append(placeholders, "("+strings.Join(marks, ", ")+")")
	}
	if _, err := b.db.Exec(`INSERT INTO `+b.table+` (`+strings.Join(b.columns, ", ")+`) VALUES `+strings.Join(placeholders, ", "), args...); err != nil {
		b.t.Fatal(err)
	}
	b.rows = nil
}

// facts writes request logs and quota reports the way the bridge records
// them.
type facts struct {
	host     *fakeHost
	requests *batch
	reports  *batch
	windows  *batch
}

func newFacts(t *testing.T, host *fakeHost) *facts {
	f := &facts{host: host,
		requests: newBatch(t, host.db, "request_logs", "request_id", "created_at", "account_id", "endpoint", "model", "status_code",
			"latency_ms", "upstream_cost_micro", "unpriced", "accounting"),
		reports: newBatch(t, host.db, "quota_reports", "id", "account_id", "request_id", "at_ns"),
		windows: newBatch(t, host.db, "quota_report_windows", "report_id", "account_id", "limit_key", "seconds",
			"at_ns", "used_percent", "reset_ns")}
	f.windows.before = []*batch{f.reports}
	return f
}

// request records a priced or unpriced request with complete usage.
func (f *facts) request(authIndex string, at time.Time, latency time.Duration, usd float64, model string, priced bool) {
	f.requestUsage(authIndex, at, latency, usd, model, priced, "complete")
}

// requestUsage records a request with the given accounting quality.
func (f *facts) requestUsage(authIndex string, at time.Time, latency time.Duration, usd float64, model string, priced bool, accounting string) {
	id := f.host.nextID.Add(1)
	f.requests.add(testUUID(1, id), at.UTC(), authIndex, "/v1/messages", model, 200, max(latency.Milliseconds(), 0),
		int64(math.Round(usd*1e6)), !priced, accounting)
}

// report records a quota report with its windows.
func (f *facts) report(authIndex string, at time.Time, windows ...testWindow) {
	id := f.host.nextID.Add(1)
	f.reports.add(id, authIndex, testUUID(2, id), nanos(at))
	for _, window := range windows {
		f.windows.add(id, authIndex, window.limit, window.seconds, nanos(at), window.used, nanos(window.reset))
	}
}

func (f *facts) flush() {
	f.requests.flush()
	f.reports.flush()
	f.windows.flush()
}

// claudeWindows are a report's unified 5-hour and 7-day windows.
func claudeWindows(obs Observation) []testWindow {
	return []testWindow{{"unified", 18000, obs.Used5h, obs.Reset5h}, {"unified", 604800, obs.Used7d, obs.Reset7d}}
}

type testWindow struct {
	limit   string
	seconds int64
	used    float64
	reset   time.Time
}
