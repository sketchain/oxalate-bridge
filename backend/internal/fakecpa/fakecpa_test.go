package fakecpa

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, c *CPA, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.URL()+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.Key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func TestRateLimitHeadersAndDrift(t *testing.T) {
	c := New("t")
	defer c.Close()
	resp := post(t, c, `{"model":"claude-opus-4-8","stream":true}`)
	if resp.Header.Get("anthropic-ratelimit-unified-5h-utilization") != "0.1000" ||
		resp.Header.Get("anthropic-ratelimit-unified-status") != "allowed" || resp.Header.Get("anthropic-ratelimit-unified-7d-reset") == "" {
		t.Fatalf("headers %v", resp.Header)
	}
	// Without Drift the reported usage does not move.
	c.Set(func(c *CPA) {})
	if c.FiveUsed != 10 {
		t.Fatalf("usage moved without drift: %v", c.FiveUsed)
	}
	c.Set(func(c *CPA) { c.Drift = true })
	post(t, c, `{"model":"claude-opus-4-8"}`)
	c.Set(func(x *CPA) {
		if x.FiveUsed <= 10 || x.WeekUsed <= 20 {
			t.Errorf("drift did not add usage: %v %v", x.FiveUsed, x.WeekUsed)
		}
		x.FiveReset = time.Now().Add(-time.Minute)
	})
	post(t, c, `{"model":"claude-opus-4-8"}`)
	c.Set(func(x *CPA) {
		if !x.FiveReset.After(time.Now()) || x.FiveUsed > 5 {
			t.Errorf("window did not roll over: reset %v used %v", x.FiveReset, x.FiveUsed)
		}
	})
}

func TestUnifiedHeadersShape(t *testing.T) {
	c := New("h")
	defer c.Close()
	c.Set(func(c *CPA) { c.FiveUsed, c.WeekUsed = 85, 40 })
	resp := post(t, c, `{"model":"claude-opus-4-8"}`)
	for name, want := range map[string]string{
		"anthropic-ratelimit-unified-status":               "allowed_warning",
		"anthropic-ratelimit-unified-representative-claim": "five_hour",
		"anthropic-ratelimit-unified-5h-status":            "allowed_warning",
		"anthropic-ratelimit-unified-7d-status":            "allowed",
		"anthropic-ratelimit-unified-7d-utilization":       "0.4000",
		"anthropic-ratelimit-unified-overage-status":       "rejected",
	} {
		if got := resp.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if resp.Header.Get("anthropic-organization-id") == "" || resp.Header.Get("anthropic-ratelimit-unified-reset") == "" {
		t.Fatalf("headers %v", resp.Header)
	}
}

func mgmt(t *testing.T, c *CPA, method, path, key, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, c.URL()+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(raw)
}

func TestManagementAPI(t *testing.T) {
	c := New("m")
	defer c.Close()
	if code, _ := mgmt(t, c, "GET", "/v8/management/credentials", "wrong", ""); code != 401 {
		t.Fatalf("wrong key: %d", code)
	}
	code, body := mgmt(t, c, "GET", "/v8/management/credentials?auth_index="+c.AuthIndex(), c.ManagementKey, "")
	if code != 200 || !strings.Contains(body, `"auth_index":"acct-m"`) || !strings.Contains(body, `"provider":"claude"`) {
		t.Fatalf("credentials: %d %s", code, body)
	}
	if _, body := mgmt(t, c, "GET", "/v8/management/credentials?auth_index=other", c.ManagementKey, ""); !strings.Contains(body, `"files":[]`) {
		t.Fatalf("filter: %s", body)
	}
	// A cooling credential makes CPA refuse on its own, without upstream headers.
	retry := time.Now().Add(time.Hour)
	c.Set(func(c *CPA) { c.Credential.NextRetryAfter = &retry })
	resp := post(t, c, `{"model":"claude-opus-4-8"}`)
	if resp.StatusCode != 503 || resp.Header.Get("anthropic-ratelimit-unified-status") != "" {
		t.Fatalf("cooling relay: %d %v", resp.StatusCode, resp.Header)
	}
	if code, _ := mgmt(t, c, "POST", "/v8/management/routing/cooldown/reset", c.ManagementKey, `{"auth_index":"acct-m"}`); code != 200 {
		t.Fatalf("reset: %d", code)
	}
	if resp := post(t, c, `{"model":"claude-opus-4-8"}`); resp.StatusCode != 200 {
		t.Fatalf("after reset: %d", resp.StatusCode)
	}
	// A disabled credential stays disabled.
	c.Set(func(c *CPA) { c.Credential.Disabled = true })
	mgmt(t, c, "POST", "/v8/management/routing/cooldown/reset", c.ManagementKey, `{"auth_index":"acct-m"}`)
	if resp := post(t, c, `{"model":"claude-opus-4-8"}`); resp.StatusCode != 503 {
		t.Fatalf("disabled: %d", resp.StatusCode)
	}
	if c.CooldownResets != 2 || len(c.ManagementRequests()) != 5 {
		t.Fatalf("resets %d, requests %d", c.CooldownResets, len(c.ManagementRequests()))
	}
	// Without a secret key the management API does not exist.
	c.Set(func(c *CPA) { c.ManagementKey = "" })
	if code, _ := mgmt(t, c, "GET", "/v8/management/credentials", "", ""); code != 404 {
		t.Fatalf("no key: %d", code)
	}
}
