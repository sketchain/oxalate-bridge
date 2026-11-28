package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/sketchain/oxalate-bridge/backend/internal/fakecpa"
	"github.com/sketchain/oxalate-bridge/backend/internal/testutil"
)

// errorCode returns error.code of a panel error body.
func errorCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		code, _ := e["code"].(string)
		return code
	}
	return ""
}

func TestClaudeOnlyPlansAndQuotaAccounts(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true})
	ctx := context.Background()

	// Plans: only claude.
	var body map[string]any
	if code := e.admin.do("POST", "/admin/plans", map[string]any{"name": "GPT", "subscription": "chatgpt",
		"weekly_quota_micro": 1, "price_micro": 0, "duration_value": 1, "duration_unit": "month"}, &body); code != 400 || errorCode(body) != "unsupported_subscription" {
		t.Fatalf("chatgpt plan: %d %v", code, body)
	}
	// Accounts: an instance whose management API refuses the key cannot be
	// imported, nor can one with a tier the settings do not define.
	other := fakecpa.New("other")
	t.Cleanup(other.Close)
	body = nil
	if code := e.admin.do("POST", "/admin/accounts", map[string]any{"name": "E", "base_url": other.URL(), "cpa_key": other.Key,
		"tier": "max5x", "management_key": "wrong-key"}, &body); code != 422 || errorCode(body) != "upstream_validation_failed" ||
		!strings.Contains(fmt.Sprint(body), "management API") {
		t.Fatalf("wrong management key: %d %v", code, body)
	}
	body = nil
	if code := e.admin.do("POST", "/admin/accounts", map[string]any{"name": "E", "base_url": other.URL(), "cpa_key": other.Key,
		"tier": "team"}, &body); code != 400 {
		t.Fatalf("unknown tier: %d %v", code, body)
	}
	if n := e.scalar("SELECT count(*) FROM accounts"); n != 1 {
		t.Fatalf("accounts %d", n)
	}
	// The cpa-quota columns are gone.
	if n := e.scalar("SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'accounts' AND column_name IN ('subscription','provider','instance','quota_token_enc')"); n != 0 {
		t.Fatalf("stale columns %d", n)
	}
	// Adding a management key learns the credential's auth index; the key
	// itself never comes back, and its use is audited.
	acc := e.admin.must("PATCH", "/admin/accounts/"+e.accA, map[string]any{"management_key": e.cpaA.ManagementKey}, 200)
	if acc["has_management_key"] != true || acc["auth_index"] != "acct-a" || acc["health"] == nil || strings.Contains(fmt.Sprint(acc), e.cpaA.ManagementKey) {
		t.Fatalf("account with management key %v", acc)
	}
	if n := e.scalar("SELECT count(*) FROM management_key_uses WHERE account_id = $1", e.accA); n == 0 {
		t.Fatal("management key use not audited")
	}
	// An existing account whose CPA stops listing its credential: edits
	// and tests fail with the same reason.
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Credential.AuthIndex = "acct-other" })
	body = nil
	if code := e.admin.do("PATCH", "/admin/accounts/"+e.accA, map[string]any{"note": "x"}, &body); code != 422 || errorCode(body) != "upstream_validation_failed" {
		t.Fatalf("edit: %d %v", code, body)
	}
	res := e.admin.must("POST", "/admin/accounts/"+e.accA+"/test", nil, 200)
	if res["ok"] != false || res["models_ok"] != true || res["management_ok"] != false || !strings.Contains(res["management_error"].(string), "no matching") {
		t.Fatalf("test result %v", res)
	}
	// Removing the key brings the old behaviour back.
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Credential.AuthIndex = "acct-a" })
	if acc := e.admin.must("PATCH", "/admin/accounts/"+e.accA, map[string]any{"management_key": ""}, 200); acc["has_management_key"] != false || acc["health"] != nil {
		t.Fatalf("key removed %v", acc)
	}
	_ = ctx
}

func TestModelsListIsUnionOfEnabledAccounts(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true, secondAcct: true})
	ctx := context.Background()
	e.cpaB.Set(func(c *fakecpa.CPA) { c.Models = []string{"claude-sonnet-4.6", "claude-haiku-4-5"} })
	testutil.Must(t, e.rep.App.Jobs.PollModels(ctx))
	testutil.Must(t, e.rep.App.Cat.ReloadRedis(ctx))
	models := func() []string {
		req, _ := http.NewRequest("GET", e.rep.URL()+"/v1/models", nil)
		req.Header.Set("X-Api-Key", e.key)
		resp, err := http.DefaultClient.Do(req)
		testutil.Must(t, err)
		defer resp.Body.Close()
		var out struct {
			Data []struct{ ID, Type string }
		}
		testutil.Must(t, json.NewDecoder(resp.Body).Decode(&out))
		var ids []string
		for _, m := range out.Data {
			ids = append(ids, m.ID)
		}
		return ids
	}
	got := strings.Join(models(), ",")
	if got != "claude-opus-4-8,claude-sonnet-4.6,claude-haiku-4-5" {
		t.Fatalf("models %s", got)
	}
	e.admin.must("PUT", "/admin/accounts/"+e.accB+"/enabled", map[string]any{"enabled": false}, 200)
	if got := strings.Join(models(), ","); got != "claude-opus-4-8,claude-sonnet-4.6" {
		t.Fatalf("models after disabling B: %s", got)
	}
}

func TestSessionInvalidation(t *testing.T) {
	e := setup(t, envOpts{noPlan: true})
	ctx := context.Background()
	st := e.rep.App.St
	sessions := func() int {
		n, err := st.R.SCard(ctx, st.UserSessionsKey(e.userID)).Result()
		testutil.Must(t, err)
		return int(n)
	}
	login := func(password string) *client {
		c := newClient(t, e.rep.URL())
		c.login("alice", password)
		return c
	}
	alive := func(c *client) bool { return c.do("GET", "/me", nil, nil) == 200 }

	// Self-service change: the current session stays, the others go.
	u1 := e.user
	u2 := login("alice-password")
	if sessions() != 2 {
		t.Fatalf("sessions %d", sessions())
	}
	u1.must("POST", "/me/password", map[string]any{"old_password": "alice-password", "new_password": "alice-password-2"}, 204)
	if !alive(u1) || alive(u2) || sessions() != 1 {
		t.Fatalf("after own change: u1 %v u2 %v sessions %d", alive(u1), alive(u2), sessions())
	}

	// Admin password reset: every session goes.
	u3 := login("alice-password-2")
	e.admin.must("PATCH", "/admin/users/"+e.userID.String(), map[string]any{"password": "alice-password-3"}, 200)
	if alive(u1) || alive(u3) || sessions() != 0 {
		t.Fatal("sessions survived an admin password reset")
	}
	// The admin's own session is untouched.
	if !alive(e.admin) {
		t.Fatal("admin session lost")
	}

	// Role change: every session goes.
	u4, u5 := login("alice-password-3"), login("alice-password-3")
	e.admin.must("PATCH", "/admin/users/"+e.userID.String(), map[string]any{"role": "admin"}, 200)
	if alive(u4) || alive(u5) || sessions() != 0 {
		t.Fatal("sessions survived a role change")
	}
	// Other edits (note, limits) keep sessions.
	u6 := login("alice-password-3")
	e.admin.must("PATCH", "/admin/users/"+e.userID.String(), map[string]any{"note": "vip", "max_concurrency": 5}, 200)
	if !alive(u6) {
		t.Fatal("unrelated edit dropped the session")
	}
	// Disabling: every session goes (the session key itself is deleted, not
	// just refused by the status check).
	tokens, err := st.UserSessions(ctx, e.userID)
	testutil.Must(t, err)
	e.admin.must("PATCH", "/admin/users/"+e.userID.String(), map[string]any{"status": "disabled"}, 200)
	for _, tok := range tokens {
		if n, _ := st.R.Exists(ctx, st.SessionKey(tok)).Result(); n != 0 {
			t.Fatal("session key survived disabling")
		}
	}
	if alive(u6) || sessions() != 0 {
		t.Fatal("session survived disabling")
	}
	// Logout removes the token from the set.
	e.admin.must("PATCH", "/admin/users/"+e.userID.String(), map[string]any{"status": "active"}, 200)
	u7 := login("alice-password-3")
	if sessions() != 1 {
		t.Fatalf("sessions %d", sessions())
	}
	u7.must("POST", "/auth/logout", nil, 204)
	if sessions() != 0 {
		t.Fatalf("logout left %d sessions", sessions())
	}
}

func TestAccountDeleteProtection(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, secondAcct: true})
	var body map[string]any
	if code := e.admin.do("DELETE", "/admin/accounts/"+e.accA, nil, &body); code != 409 || errorCode(body) != "account_has_subscriptions" {
		t.Fatalf("delete with active subscription: %d %v", code, body)
	}
	subs := body["error"].(map[string]any)["subscriptions"].([]any)
	if len(subs) != 1 {
		t.Fatalf("subscriptions %v", subs)
	}
	s := subs[0].(map[string]any)
	if s["id"] != e.subID || s["user_id"] != e.userID.String() || s["username"] != "alice" || s["status"] != "active" || s["plan_name"] != "Pro" {
		t.Fatalf("blocking subscription %v", s)
	}
	// Disabling is still allowed.
	e.admin.must("PUT", "/admin/accounts/"+e.accA+"/enabled", map[string]any{"enabled": false}, 200)

	// A pending subscription assigned to B blocks B; once cancelled B can go.
	bought := e.user.must("POST", "/plans/"+e.planID+"/purchase", map[string]any{}, 201)
	pending := bought["id"].(string)
	if bought["status"] != "pending_assignment" {
		t.Fatalf("purchase %v", bought)
	}
	e.admin.must("POST", "/admin/subscriptions/"+pending+"/assign", map[string]any{"account_id": e.accB}, 200)
	body = nil
	if code := e.admin.do("DELETE", "/admin/accounts/"+e.accB, nil, &body); code != 409 {
		t.Fatalf("delete B: %d %v", code, body)
	}
	e.admin.must("POST", "/admin/subscriptions/"+pending+"/cancel", map[string]any{"refund_micro": 0}, 200)
	e.admin.must("DELETE", "/admin/accounts/"+e.accB, nil, 204)

	// A, after its subscription is cancelled.
	e.admin.must("POST", "/admin/subscriptions/"+e.subID+"/cancel", map[string]any{"refund_micro": 0}, 200)
	e.admin.must("DELETE", "/admin/accounts/"+e.accA, nil, 204)
	// Binding to a deleted account fails.
	body = nil
	if code := e.admin.do("POST", "/admin/subscriptions", map[string]any{"user_id": e.userID, "plan_id": e.planID, "account_id": e.accA}, &body); code != 404 {
		t.Fatalf("grant on deleted account: %d %v", code, body)
	}
}

func TestLocalQuotaEndpoints(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true})
	ctx := context.Background()
	base := "/admin/accounts/" + e.accA
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := e.rep.App.Pool.Exec(ctx, sql, args...)
		testutil.Must(t, err)
	}

	// Admin only.
	if code := e.user.do("GET", base+"/estimate", nil, nil); code != 403 {
		t.Fatalf("user access %d", code)
	}
	// Estimate: 404 until the estimator wrote one.
	var body map[string]any
	if code := e.admin.do("GET", base+"/estimate", nil, &body); code != 404 {
		t.Fatalf("estimate before data: %d %v", code, body)
	}
	// A relayed response's unified headers become the account's report:
	// one row per attempt, the 5-hour and weekly windows in percent.
	resp, out := e.relay("/v1/messages", []byte(`{"model":"claude-opus-4-8","max_tokens":8,"messages":[]}`), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("relay %d %s", resp.StatusCode, out)
	}
	e.persist()
	if n := e.scalar("SELECT count(*) FROM quota_reports WHERE account_id = $1 AND status = 'allowed'", e.accA); n != 1 {
		t.Fatalf("reports %d", n)
	}
	if n := e.scalar(`SELECT count(*) FROM quota_report_windows WHERE account_id = $1 AND limit_key = 'unified'
		AND ((seconds = 18000 AND used_percent = 10) OR (seconds = 604800 AND used_percent = 20)) AND reset_ns > 0`, e.accA); n != 2 {
		t.Fatalf("report windows %d", n)
	}
	// The refresh writes the estimate (k still cold on one report).
	testutil.Must(t, e.rep.App.Jobs.RefreshQuota(ctx))
	est := e.admin.must("GET", base+"/estimate", nil, 200)
	if est["account_id"] != e.accA || est["tier"] != "max5x" || est["used_5h"].(float64) != 10 || est["used_7d"].(float64) != 20 ||
		est["detail"] == nil || est["excluded"] == nil {
		t.Fatalf("estimate %v", est)
	}
	// The routing snapshot now comes from the estimate.
	if snap := e.rep.App.Cat.Snapshot(uuid.MustParse(e.accA)); snap == nil || snap.Account.FiveHour == nil || snap.Account.FiveHour.UsedPercent != 10 {
		t.Fatalf("snapshot %+v", snap)
	}

	// k trend: days window, oldest first.
	today := time.Now().UTC().Truncate(24 * time.Hour)
	exec(`DELETE FROM quota_k_trend_daily`)
	for _, d := range []int{0, 5, 40} {
		exec(`INSERT INTO quota_k_trend_daily (account_id, day, gain_5h, gain_7d, k, segments, excluded_segments, cost_usd, gain)
			VALUES ($1, $2, 10, 1.6, 6.25, 12, 1, 0.9, 11)`, e.accA, today.AddDate(0, 0, -d))
	}
	exec(`INSERT INTO quota_k_trend_daily (account_id, day, gain_5h, gain_7d, k, segments, excluded_segments, cost_usd, gain)
		VALUES ($1, $2, 1, 1, NULL, 1, 0, 0, 1)`, uuid.New(), today)
	kt := e.admin.must("GET", base+"/k-trend", nil, 200)
	items := kt["items"].([]any)
	if kt["days"].(float64) != 30 || len(items) != 2 || items[1].(map[string]any)["day"] != today.Format("2006-01-02") {
		t.Fatalf("k trend %v", kt)
	}
	if kt := e.admin.must("GET", base+"/k-trend?days=41", nil, 200); len(kt["items"].([]any)) != 3 {
		t.Fatalf("k trend 41 days %v", kt)
	}
	for _, bad := range []string{"0", "366"} {
		if code := e.admin.do("GET", base+"/k-trend?days="+bad, nil, nil); code != 400 {
			t.Fatalf("days=%s: %d", bad, code)
		}
	}

	// Quota series: 2500 points one minute apart -> downsampled to <= 2000,
	// other limits and window lengths ignored.
	start := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Minute)
	exec(`INSERT INTO quota_reports (account_id, request_id, at_ns, status)
		SELECT $1, gen_random_uuid(), $2::bigint + i * 60000000000, 'allowed' FROM generate_series(0, 2499) AS i`, e.accA, start.UnixNano())
	exec(`INSERT INTO quota_report_windows (report_id, account_id, limit_key, seconds, at_ns, used_percent, reset_ns)
		SELECT id, account_id, 'unified', 18000, at_ns, (id % 100)::double precision, at_ns + 3600000000000 FROM quota_reports
		WHERE at_ns BETWEEN $1 AND $2`, start.UnixNano(), start.Add(2500*time.Minute).UnixNano())
	exec(`INSERT INTO quota_report_windows (report_id, account_id, limit_key, seconds, at_ns, used_percent, reset_ns)
		SELECT id, account_id, 'unified', 604800, at_ns, 50, 0 FROM quota_reports WHERE at_ns IN ($1, $2)`,
		start.Add(10*time.Minute).UnixNano(), start.Add(20*time.Minute).UnixNano())
	exec(`INSERT INTO quota_report_windows (report_id, account_id, limit_key, seconds, at_ns, used_percent, reset_ns)
		SELECT id, account_id, 'other', 18000, at_ns, 1, 0 FROM quota_reports WHERE at_ns = $1`, start.Add(30*time.Minute).UnixNano())
	sFrom, sTo := start.Format(time.RFC3339), start.Add(2500*time.Minute).Format(time.RFC3339)
	qs := e.admin.must("GET", base+"/quota-series?window=5h&from="+sFrom+"&to="+sTo, nil, 200)
	pts := qs["items"].([]any)
	if qs["downsampled"] != true || qs["total_points"].(float64) != 2500 || len(pts) > 2000 || len(pts) < 1250 || qs["bucket_seconds"] == nil {
		t.Fatalf("downsampled series: %v points, %v", len(pts), qs["total_points"])
	}
	last := pts[len(pts)-1].(map[string]any)
	if lastAt, _ := time.Parse(time.RFC3339, last["at"].(string)); !lastAt.Equal(start.Add(2499 * time.Minute)) {
		t.Fatalf("last point %v", last)
	}
	// A shorter range is returned as is, with reset_at.
	qs = e.admin.must("GET", base+"/quota-series?window=5h&from="+sFrom+"&to="+start.Add(100*time.Minute).Format(time.RFC3339), nil, 200)
	pts = qs["items"].([]any)
	if qs["downsampled"] != false || len(pts) != 100 || pts[0].(map[string]any)["reset_at"] == nil || qs["bucket_seconds"] != nil {
		t.Fatalf("plain series %d %v", len(pts), qs["downsampled"])
	}
	if qs := e.admin.must("GET", base+"/quota-series?window=7d&from="+sFrom+"&to="+sTo, nil, 200); len(qs["items"].([]any)) != 2 {
		t.Fatalf("7d series %v", qs)
	}

	// Admin operations: rebuild, weights, calibrations.
	if code := e.admin.do("POST", "/admin/quota/rebuild", nil, nil); code != 204 {
		t.Fatalf("rebuild %d", code)
	}
	if w := e.admin.must("GET", "/admin/quota/weights", nil, 200); w["weights"] == nil {
		t.Fatalf("weights %v", w)
	}
	if cal := e.admin.must("GET", "/admin/quota/calibrations", nil, 200); cal["items"] == nil {
		t.Fatalf("calibrations %v", cal)
	}
	if code := e.admin.do("DELETE", "/admin/quota/calibrations/999", nil, &body); code != 404 {
		t.Fatalf("delete missing calibration %d %v", code, body)
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	testutil.Must(t, json.Unmarshal([]byte(a), &x))
	testutil.Must(t, json.Unmarshal([]byte(b), &y))
	ax, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return bytes.Equal(ax, by)
}

func TestAvailabilityEndpoint(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000})
	ctx := context.Background()
	raw := func(c *client) (map[string]any, string) {
		var r json.RawMessage
		if code := c.do("GET", "/me/availability", nil, &r); code != 200 {
			t.Fatalf("availability %d %s", code, r)
		}
		var m map[string]any
		testutil.Must(t, json.Unmarshal(r, &m))
		return m, string(r)
	}
	av, text := raw(e.user)
	// Nothing about upstream accounts leaks.
	for _, leak := range []string{e.accA, e.cpaA.URL(), "acct-a", "accounts"} {
		if strings.Contains(text, leak) {
			t.Fatalf("availability leaks %q: %s", leak, text)
		}
	}
	if av["estimated"] != true || av["computed_at"] == nil || av["balance_available_micro"].(float64) != 1_000_000 {
		t.Fatalf("availability %s", text)
	}
	// Fake quota: 5h remaining 0.9 × 10 × 0.9 = $8.1; week remaining $72;
	// the plan reserves its $10 quota on the only account.
	normal := gjson.Get(text, "normal.#(horizon==\"1h\")")
	if normal.Get("pool_micro").Int() != 8_100_000 || normal.Get("available_micro").Int() != 1_000_000 || !normal.Get("limited_by_balance").Bool() {
		t.Fatalf("normal 1h %s", normal.Raw)
	}
	if f := gjson.Get(text, "force.#(horizon==\"1h\")"); f.Get("pool_micro").Int() != 8_100_000 {
		t.Fatalf("force 1h %s", f.Raw)
	}
	plans := gjson.Get(text, "plans").Array()
	if len(plans) != 1 {
		t.Fatalf("plans %s", text)
	}
	p := plans[0]
	if p.Get("status").String() != "active" || p.Get("account_status").String() != "normal" || p.Get("remaining_micro").Int() != 10_000_000 ||
		p.Get("five_hour.available_micro").Int() != 8_100_000 || p.Get("five_hour.reset_at").String() == "" ||
		p.Get("period.available_micro").Int() != 10_000_000 || p.Get("period.ends_at").String() == "" {
		t.Fatalf("plan %s", p.Raw)
	}
	// The cache was written on the miss; the leader refresh rewrites it.
	key := e.rep.App.St.Key("avail")
	if n, _ := e.rep.App.St.R.Exists(ctx, key).Result(); n != 1 {
		t.Fatal("availability not cached")
	}
	time.Sleep(10 * time.Millisecond)
	_, err := e.rep.App.Avail.Refresh(ctx)
	testutil.Must(t, err)
	av2, _ := raw(e.user)
	t1, _ := time.Parse(time.RFC3339Nano, av["computed_at"].(string))
	t2, _ := time.Parse(time.RFC3339Nano, av2["computed_at"].(string))
	if !t2.After(t1) {
		t.Fatalf("leader refresh did not update the cache: %v -> %v", t1, t2)
	}
	// A pending subscription shows only its status.
	bought := e.user.must("POST", "/plans/"+e.planID+"/purchase", map[string]any{}, 201)
	_, text = raw(e.user)
	pend := gjson.Get(text, "plans.#(status==\"pending_assignment\")")
	if pend.Get("subscription_id").String() != bought["id"] || pend.Get("five_hour").Type != gjson.Null || pend.Get("remaining_micro").Type != gjson.Null {
		t.Fatalf("pending plan %s", pend.Raw)
	}
	// Admins get their own view.
	av3, _ := raw(e.admin)
	if len(av3["plans"].([]any)) != 0 || av3["balance_available_micro"].(float64) != 0 {
		t.Fatalf("admin view %v", av3)
	}
}
