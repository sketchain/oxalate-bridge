package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/sketchain/oxalate-bridge/backend/internal/fakecpa"
	"github.com/sketchain/oxalate-bridge/backend/internal/testutil"
)

// The fake sends the full set of unified-limit headers, the organization id
// and CPA's own headers. Clients get only the whitelisted ones, plain and
// streamed, while the bridge still records the quota report.
func TestResponseHeaderWhitelist(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true})
	e.cpaA.Push(fakecpa.Reply{Status: 200, Body: `{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-4-8","usage":{"input_tokens":10,"output_tokens":5}}`,
		Header: map[string]string{"X-Cpa-Instance": "a", "Server": "cpa/1.0", "Via": "1.1 cpa"}})
	check := func(label string, resp *http.Response) {
		t.Helper()
		for name := range resp.Header {
			low := strings.ToLower(name)
			if strings.HasPrefix(low, "anthropic-ratelimit") || low == "anthropic-organization-id" || strings.HasPrefix(low, "x-cpa") || low == "via" {
				t.Fatalf("%s: header %s reached the client", label, name)
			}
		}
		if resp.Header.Get("Request-Id") == "" {
			t.Fatalf("%s: request-id missing: %v", label, resp.Header)
		}
	}
	// A forced reply carries no rate-limit headers of its own, so the first
	// call also checks the fake added them (the unforced calls below do).
	resp, out := e.relay("/v1/messages", []byte(`{"model":"claude-opus-4-8","messages":[]}`), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("relay %d %s", resp.StatusCode, out)
	}
	check("forced", resp)
	resp, out = e.relay("/v1/messages", []byte(`{"model":"claude-opus-4-8","messages":[]}`), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("relay %d %s", resp.StatusCode, out)
	}
	check("plain", resp)
	resp, out = e.relay("/v1/messages", []byte(`{"model":"claude-opus-4-8","stream":true,"messages":[]}`), nil)
	if resp.StatusCode != 200 || !strings.Contains(string(out), "message_stop") {
		t.Fatalf("stream %d %s", resp.StatusCode, out)
	}
	check("stream", resp)
	// The upstream really sent them: the quota reports were recorded.
	e.persist()
	testutil.Eventually(t, 5*time.Second, func() bool {
		return e.scalar("SELECT count(*) FROM quota_reports WHERE account_id = $1 AND status = 'allowed'", e.accA) >= 2
	}, "quota reports recorded")
	if e.scalar("SELECT count(DISTINCT seconds) FROM quota_report_windows WHERE account_id = $1", e.accA) != 2 {
		t.Fatal("5-hour and weekly windows not both recorded")
	}
}

// Exposed models: the global list filters /v1/models and /v1/messages, an
// account's own list narrows what it is given, and the key allowlist
// narrows the rest.
func TestExposedModels(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true, secondAcct: true})
	ctx := context.Background()
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Models = []string{"claude-opus-4-8", "claude-sonnet-4.6"} })
	e.cpaB.Set(func(c *fakecpa.CPA) { c.Models = []string{"claude-sonnet-4.6", "claude-haiku-4-5"} })
	testutil.Must(t, e.rep.App.Jobs.PollModels(ctx))
	testutil.Must(t, e.rep.App.Cat.ReloadRedis(ctx))
	models := func() string {
		t.Helper()
		req, _ := http.NewRequest("GET", e.rep.URL()+"/v1/models", nil)
		req.Header.Set("X-Api-Key", e.key)
		resp, err := http.DefaultClient.Do(req)
		testutil.Must(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var ids []string
		for _, id := range gjson.GetBytes(raw, "data.#.id").Array() {
			ids = append(ids, id.String())
		}
		return strings.Join(ids, ",")
	}
	relay := func(model string) (int, string, int, int) {
		t.Helper()
		a, b := len(e.cpaA.Requests()), len(e.cpaB.Requests())
		resp, out := e.relay("/v1/messages", []byte(`{"model":"`+model+`","messages":[]}`), nil)
		return resp.StatusCode, gjson.GetBytes(out, "error.code").String(), len(e.cpaA.Requests()) - a, len(e.cpaB.Requests()) - b
	}
	reload := func() {
		t.Helper()
		e.waitOutbox()
		testutil.Must(t, e.rep.App.Cat.ReloadDB(ctx))
	}
	if got := models(); got != "claude-opus-4-8,claude-sonnet-4.6,claude-haiku-4-5" {
		t.Fatalf("all models: %s", got)
	}

	// Global list: haiku is no longer offered nor relayed.
	e.admin.must("PATCH", "/admin/settings", map[string]any{"exposed_models": []string{"claude-opus-4-8", "Claude-Sonnet-4.6"}}, 200)
	if got := models(); got != "claude-opus-4-8,claude-sonnet-4.6" {
		t.Fatalf("global list: %s", got)
	}
	if code, ec, a, b := relay("claude-haiku-4-5"); code == 200 || a+b != 0 {
		t.Fatalf("hidden model relayed: %d %s A=%d B=%d", code, ec, a, b)
	}

	// Account A's own list keeps only opus: sonnet goes to B alone.
	acc := e.admin.must("PATCH", "/admin/accounts/"+e.accA, map[string]any{"exposed_models": []string{"claude-opus-4-8"}}, 200)
	if eff, _ := json.Marshal(acc["exposed_models_effective"]); string(eff) != `["claude-opus-4-8"]` {
		t.Fatalf("effective list %s", eff)
	}
	reload()
	for i := 0; i < 4; i++ {
		if code, _, a, b := relay("claude-sonnet-4.6"); code != 200 || a != 0 || b != 1 {
			t.Fatalf("sonnet routed to A: %d A=%d B=%d", code, a, b)
		}
	}
	if code, _, a, _ := relay("claude-opus-4-8"); code != 200 || a != 1 {
		t.Fatalf("opus: %d A=%d", code, a)
	}
	// An account list cannot widen the global one: B exposing haiku
	// changes nothing.
	e.admin.must("PATCH", "/admin/accounts/"+e.accB, map[string]any{"exposed_models": []string{"claude-haiku-4-5", "claude-sonnet-4.6"}}, 200)
	reload()
	if got := models(); got != "claude-opus-4-8,claude-sonnet-4.6" {
		t.Fatalf("account widened the list: %s", got)
	}
	// With A disabled, opus has no usable account and leaves /v1/models.
	e.admin.must("PUT", "/admin/accounts/"+e.accA+"/enabled", map[string]any{"enabled": false}, 200)
	reload()
	if got := models(); got != "claude-sonnet-4.6" {
		t.Fatalf("without A: %s", got)
	}
	e.admin.must("PUT", "/admin/accounts/"+e.accA+"/enabled", map[string]any{"enabled": true}, 200)
	// Back to inheriting (null), and the key allowlist narrows the rest.
	e.admin.must("PATCH", "/admin/accounts/"+e.accA, map[string]any{"exposed_models": nil}, 200)
	reload()
	e.patchKey(map[string]any{"model_allowlist": []string{"claude-opus-4-8"}})
	if got := models(); got != "claude-opus-4-8" {
		t.Fatalf("key allowlist: %s", got)
	}
}

// With a management key, an upstream 401 is judged by the management API:
// a healthy credential is never marked, one that needs a sign-in is marked
// at once.
func TestAuthErrorJudgedByManagementAPI(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true, secondAcct: true})
	ctx := context.Background()
	app := e.rep.App
	app.Router.Rand = func() float64 { return 0 }
	e.admin.must("PATCH", "/admin/accounts/"+e.accA, map[string]any{"management_key": e.cpaA.ManagementKey}, 200)
	e.waitOutbox()
	testutil.Must(t, app.Cat.ReloadDB(ctx))
	errored := func() int64 {
		return e.scalar("SELECT count(*) FROM accounts WHERE id = $1 AND error_status", e.accA)
	}
	body := []byte(`{"model":"claude-opus-4-8","messages":[]}`)
	for i := 0; i < 3; i++ {
		testutil.Must(t, app.St.ClearCooldown(ctx, mustUUID(e.accA)))
		e.cpaA.Push(fakecpa.Reply{Status: 401, Body: `{"error":"flaky"}`})
		if resp, _ := e.relay("/v1/messages", body, map[string]string{"X-Session-ID": "h" + string(rune('a'+i))}); resp.StatusCode != 200 {
			t.Fatalf("retry %d", resp.StatusCode)
		}
	}
	testutil.Eventually(t, 5*time.Second, func() bool {
		return e.scalar("SELECT count(*) FROM management_key_uses WHERE account_id = $1 AND reason = 'auth_error_check'", e.accA) >= 3
	}, "management API consulted for each 401")
	if errored() != 0 {
		t.Fatal("healthy credential marked in error")
	}
	// The credential now needs a new sign-in: the first 401 confirms it.
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Credential.RequiresSignIn, c.Credential.Status = true, "error" })
	testutil.Must(t, app.St.ClearCooldown(ctx, mustUUID(e.accA)))
	e.cpaA.Push(fakecpa.Reply{Status: 401, Body: `{"error":"revoked"}`})
	if resp, _ := e.relay("/v1/messages", body, map[string]string{"X-Session-ID": "hz"}); resp.StatusCode != 200 {
		t.Fatalf("retry %d", resp.StatusCode)
	}
	testutil.Eventually(t, 5*time.Second, func() bool { return errored() == 1 }, "account marked in error")
	var why string
	testutil.Must(t, app.Pool.QueryRow(ctx, "SELECT error_reason FROM accounts WHERE id = $1", e.accA).Scan(&why))
	if !strings.Contains(why, "sign-in") {
		t.Fatalf("reason %q", why)
	}
}

// CPA cools a credential the bridge still sees headroom on: its refusal is
// retried on B, and a probe resets CPA's cooldown, sends one small request
// with the probe model through the business key and releases the account.
// Probes are rate-limited per account and recorded.
func TestCooledAccountProbe(t *testing.T) {
	e := setup(t, envOpts{balanceMicro: 1_000_000, noPlan: true, secondAcct: true})
	ctx := context.Background()
	app := e.rep.App
	app.Router.Rand = func() float64 { return 0 }
	e.admin.must("PATCH", "/admin/settings", map[string]any{"probe_model": "claude-sonnet-4.6"}, 200)
	e.admin.must("PATCH", "/admin/accounts/"+e.accA, map[string]any{"management_key": e.cpaA.ManagementKey, "probe_interval_seconds": 3600}, 200)
	e.waitOutbox()
	testutil.Must(t, app.Cat.ReloadDB(ctx))
	until := time.Now().Add(time.Hour)
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Credential.Unavailable, c.Credential.NextRetryAfter = true, &until })

	before := len(e.cpaA.Requests())
	resp, out := e.relay("/v1/messages", []byte(`{"model":"claude-opus-4-8","messages":[]}`), map[string]string{"X-Session-ID": "p1"})
	if resp.StatusCode != 200 || len(e.cpaB.Requests()) != 1 {
		t.Fatalf("refusal not retried on B: %d %s", resp.StatusCode, out)
	}
	testutil.Eventually(t, 5*time.Second, func() bool {
		return e.scalar("SELECT count(*) FROM account_probes WHERE account_id = $1 AND trigger = 'cpa_refusal' AND ok AND released", e.accA) == 1
	}, "automatic probe released the account")
	reqs := e.cpaA.Requests()[before:]
	if len(reqs) != 2 {
		t.Fatalf("requests on A: %d", len(reqs))
	}
	probe := reqs[1]
	if gjson.GetBytes(probe.Body, "model").String() != "claude-sonnet-4.6" || gjson.GetBytes(probe.Body, "max_tokens").Int() != 1 ||
		probe.Header.Get("Authorization") != "Bearer "+e.cpaA.Key {
		t.Fatalf("probe request %s %v", probe.Body, probe.Header)
	}
	var resets int
	e.cpaA.Set(func(c *fakecpa.CPA) { resets = c.CooldownResets })
	if resets != 1 {
		t.Fatalf("cooldown resets %d", resets)
	}
	if _, ok := app.St.Cooldown(ctx, mustUUID(e.accA)); ok {
		t.Fatal("bridge cooldown not lifted")
	}
	// A second refusal within the interval does not probe again.
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Credential.Unavailable = true })
	e.relay("/v1/messages", []byte(`{"model":"claude-opus-4-8","messages":[]}`), map[string]string{"X-Session-ID": "p2"})
	time.Sleep(300 * time.Millisecond)
	if n := e.scalar("SELECT count(*) FROM account_probes WHERE account_id = $1", e.accA); n != 1 {
		t.Fatalf("probes %d", n)
	}
	// An admin can probe at any time; the list shows both.
	res := e.admin.must("POST", "/admin/accounts/"+e.accA+"/probe", nil, 200)
	if res["model"] != "claude-sonnet-4.6" || res["ok"] != true {
		t.Fatalf("manual probe %v", res)
	}
	if n := gjson.Get(rawGet(t, e.admin, "/admin/accounts/"+e.accA+"/probes"), "items.#").Int(); n != 2 {
		t.Fatalf("probe list %d", n)
	}
	if n := gjson.Get(rawGet(t, e.admin, "/admin/accounts/"+e.accA+"/management-uses"), "items.#").Int(); n < 2 {
		t.Fatalf("management uses %d", n)
	}
	// A credential that needs a sign-in is never probed automatically.
	testutil.Must(t, app.St.R.Del(ctx, app.St.Key("probe", e.accA)).Err())
	e.cpaA.Set(func(c *fakecpa.CPA) { c.Credential.RequiresSignIn = true })
	e.admin.must("POST", "/admin/accounts/"+e.accA+"/credential-check", nil, 200)
	testutil.Must(t, app.Health.ProbeCooled(ctx))
	time.Sleep(300 * time.Millisecond)
	if n := e.scalar("SELECT count(*) FROM account_probes WHERE account_id = $1", e.accA); n != 2 {
		t.Fatalf("signed-out account probed: %d", n)
	}
}

func mustUUID(s string) uuid.UUID { return uuid.MustParse(s) }
