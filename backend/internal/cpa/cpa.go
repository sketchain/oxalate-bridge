// Package cpa talks to CLIProxyAPI instances: the model list and the
// management API (credential health, cooldown reset). It also defines the
// quota snapshot the bridge keeps per account and the local window-reset
// rule.
package cpa

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Management API paths (CPA v8).
const (
	CredentialsPath   = "/v8/management/credentials"
	CooldownResetPath = "/v8/management/routing/cooldown/reset"
)

// Window is a five_hour or week window of the quota contract.
type Window struct {
	UsedPercent  float64    `json:"used_percent"`
	ResetAt      *time.Time `json:"reset_at"`
	TotalUSD     float64    `json:"total_usd"`
	RemainingUSD float64    `json:"remaining_usd"`
}

// Account is accounts[i] of the quota contract (only the fields the bridge
// relies on).
type Account struct {
	AuthIndex    string     `json:"auth_index"`
	Tier         string     `json:"tier"`
	State        string     `json:"state"`
	SafetyFactor float64    `json:"safety_factor"`
	ObservedAt   *time.Time `json:"observed_at"`
	// K is the plugin's k = week total ÷ 5-hour total (absent on older plugins).
	K        *float64 `json:"k,omitempty"`
	FiveHour *Window  `json:"five_hour"`
	Week     *Window  `json:"week"`
}

// Client calls CPA instances.
type Client struct {
	HTTP *http.Client
}

// NewClient returns a client with short timeouts suited to control calls.
func NewClient() *Client {
	return &Client{HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// HTTPError is a non-2xx response.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("status %d: %s", e.Status, e.Body)
}

func joinURL(base, path string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid base url %q", base)
	}
	return strings.TrimRight(base, "/") + path, nil
}

func (c *Client) get(ctx context.Context, base, path, token string, out any) error {
	return c.do(ctx, http.MethodGet, base, path, token, nil, out)
}

func (c *Client) do(ctx context.Context, method, base, path, token string, in, out any) error {
	target, err := joinURL(base, path)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		snippet := string(raw)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return &HTTPError{Status: resp.StatusCode, Body: snippet}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// RefreshError is the last token refresh failure of a credential.
type RefreshError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status"`
}

// Credential is one credential in the management API's credential list.
type Credential struct {
	ID             string        `json:"id"`
	AuthIndex      string        `json:"auth_index"`
	Name           string        `json:"name"`
	Provider       string        `json:"provider"`
	Status         string        `json:"status"`
	StatusMessage  string        `json:"status_message"`
	Disabled       bool          `json:"disabled"`
	Unavailable    bool          `json:"unavailable"`
	NextRetryAfter *time.Time    `json:"next_retry_after"`
	RequiresSignIn bool          `json:"requires_sign_in"`
	RefreshError   *RefreshError `json:"refresh_error"`
	QuotaBlocked   bool          `json:"quota_blocked"`
}

// Credentials lists the instance's credentials (all when authIndex is empty).
func (c *Client) Credentials(ctx context.Context, base, managementKey, authIndex string) ([]Credential, error) {
	path := CredentialsPath
	if authIndex != "" {
		path += "?auth_index=" + url.QueryEscape(authIndex)
	}
	var out struct {
		Files []Credential `json:"files"`
	}
	if err := c.get(ctx, base, path, managementKey, &out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

// ResetCooldown clears a credential's cooldown and model states; it never
// clears a disabled credential.
func (c *Client) ResetCooldown(ctx context.Context, base, managementKey, authIndex string) error {
	return c.do(ctx, http.MethodPost, base, CooldownResetPath, managementKey, map[string]string{"auth_index": authIndex}, nil)
}

// Models fetches the model ids an instance serves (/v1/models).
func (c *Client) Models(ctx context.Context, base, key string) ([]string, error) {
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.get(ctx, base, "/v1/models", key, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// Snapshot is what the bridge stores per account after each poll.
type Snapshot struct {
	FetchedAt      time.Time `json:"fetched_at"`
	LastAttemptAt  time.Time `json:"last_attempt_at"`
	LastError      string    `json:"last_error,omitempty"`
	FailingSince   time.Time `json:"failing_since,omitzero"`
	DatabaseStatus string    `json:"database_status"`
	EstimatesReady bool      `json:"estimates_loaded"`
	Tier           string    `json:"tier"`
	Account        Account   `json:"account"`
	HasData        bool      `json:"has_data"`
}

// Stale reports whether the snapshot is too old or the plugin's database is
// unavailable.
func (s *Snapshot) Stale(now time.Time, staleAfter time.Duration) bool {
	if s == nil || !s.HasData {
		return true
	}
	if s.DatabaseStatus == "unavailable" {
		return true
	}
	return now.Sub(s.FetchedAt) > staleAfter
}

// EffectiveWindow applies the local reset rule: once now has passed the
// window's reset_at the window counts as fresh (used 0, remaining =
// safety_factor × total) without waiting for the next poll. The returned
// time is the instant from which local spend counts against the window
// (observed_at, or the reset when it happened after it).
func EffectiveWindow(w *Window, safety float64, observed time.Time, now time.Time) (Window, time.Time, bool) {
	if w == nil {
		return Window{}, observed, false
	}
	out := *w
	since := observed
	if w.ResetAt != nil && !now.Before(*w.ResetAt) {
		out.UsedPercent = 0
		out.RemainingUSD = safety * w.TotalUSD
		reset := *w.ResetAt
		if reset.After(since) {
			since = reset
		}
	}
	return out, since, true
}

// HardExhausted reports whether an account cannot take any request: a
// window at or above 100 % (after local resets).
func HardExhausted(a Account, now time.Time) (bool, string) {
	observed := time.Time{}
	if a.ObservedAt != nil {
		observed = *a.ObservedAt
	}
	if w, _, ok := EffectiveWindow(a.FiveHour, a.SafetyFactor, observed, now); ok && w.UsedPercent >= 100 {
		return true, "5h_exhausted"
	}
	if w, _, ok := EffectiveWindow(a.Week, a.SafetyFactor, observed, now); ok && w.UsedPercent >= 100 {
		return true, "week_exhausted"
	}
	return false, ""
}
