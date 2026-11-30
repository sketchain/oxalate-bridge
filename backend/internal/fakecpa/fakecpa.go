// Package fakecpa is a fake CLIProxyAPI instance serving one Claude
// subscription account: /v1/models, the Claude Messages endpoints with usage
// (JSON or SSE) and the unified rate-limit response headers Claude sends
// (CPA forwards them with passthrough-headers: true), plus the management
// API's credential list and cooldown reset. A prompt containing a refusal
// marker (see RefuseMarker) gets a safeguard refusal instead of an answer.
// Tests start it with New; cmd/fakecpa runs several of them standalone for
// local development (Drift mode).
package fakecpa

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// Reply forces the next relay response.
type Reply struct {
	Status int
	Body   string
	Header map[string]string
}

// Request is a recorded relay or management request.
type Request struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// Usage reported by the fake for each successful relay response.
type Usage struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
}

// RefreshError is a credential's last token refresh failure, as the
// management API reports it.
type RefreshError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status"`
}

// Credential is the instance's Claude credential as GET
// /v8/management/credentials lists it.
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

// cooling reports whether CPA would refuse to use the credential now.
func (c Credential) cooling(now time.Time) bool {
	return c.Disabled || c.Unavailable || c.QuotaBlocked || c.RequiresSignIn ||
		(c.NextRetryAfter != nil && c.NextRetryAfter.After(now))
}

// CPA is a fake instance.
type CPA struct {
	Server *httptest.Server
	// Instance names the fake; keys and the credential derive from it.
	Instance string
	Key      string
	// ManagementKey is the management API's secret key ("" disables the
	// management API, as CPA does without management.secret-key).
	ManagementKey string
	Models        []string
	Usage         Usage
	// Credential is what the management API reports; a disabled, cooling
	// or signed-out credential makes relay calls fail with CPA's own
	// auth_unavailable refusal.
	Credential Credential
	// OrganizationID is sent in anthropic-organization-id, as Claude does.
	OrganizationID string

	mu         sync.Mutex
	replies    []Reply
	requests   []Request
	management []Request
	// CooldownResets counts POST /v8/management/routing/cooldown/reset calls.
	CooldownResets int
	// FiveUsed / WeekUsed (percent) and the resets drive the unified
	// headers; the totals (USD per full window) drive Drift accounting.
	FiveUsed, WeekUsed   float64
	FiveTotal, WeekTotal float64
	FiveReset, WeekReset time.Time
	// ManagementStatus makes the management API answer with this status
	// (0 = normal).
	ManagementStatus int

	// BaseURL is the address of a fake served without httptest (standalone).
	BaseURL string
	// Drift makes every successful /v1/messages call add its cost to the
	// reported usage, varies the usage a little, and rolls the windows over
	// at their reset (standalone demo mode).
	Drift bool
	// Delay is waited before the first byte of a relay response.
	Delay time.Duration
}

// New starts a fake CPA on an httptest server.
func New(instance string) *CPA {
	c := NewUnstarted(instance)
	c.Server = httptest.NewServer(c)
	return c
}

// NewUnstarted builds a fake CPA without a server; serve it as an
// http.Handler and set BaseURL.
func NewUnstarted(instance string) *CPA {
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("fakecpa/" + instance))
	org, _ := uuid.FromBytes(sum[:16])
	c := &CPA{Instance: instance, Key: "cpa-key-" + instance, ManagementKey: "mgmt-key-" + instance,
		Models: []string{"claude-opus-4-8", "claude-sonnet-4.6"},
		Usage:  Usage{Input: 100, Output: 50, CacheRead: 1000, CacheWrite: 200},
		Credential: Credential{ID: "claude-" + instance + ".json", AuthIndex: "acct-" + instance, Name: "claude-" + instance + ".json",
			Provider: "claude", Status: "active"},
		OrganizationID: org.String(),
		FiveUsed:       10, WeekUsed: 20, FiveTotal: 10, WeekTotal: 100,
		FiveReset: now.Add(3 * time.Hour).Truncate(time.Second), WeekReset: now.Add(4 * 24 * time.Hour).Truncate(time.Hour)}
	return c
}

// AuthIndex is the credential's auth index.
func (c *CPA) AuthIndex() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Credential.AuthIndex
}

// ServeHTTP serves the fake.
func (c *CPA) ServeHTTP(w http.ResponseWriter, r *http.Request) { c.serve(w, r) }

// URL is the base URL.
func (c *CPA) URL() string {
	if c.Server != nil {
		return c.Server.URL
	}
	return c.BaseURL
}

// Close stops the server.
func (c *CPA) Close() {
	if c.Server != nil {
		c.Server.Close()
	}
}

// Push queues forced replies for the next relay requests.
func (c *CPA) Push(r ...Reply) {
	c.mu.Lock()
	c.replies = append(c.replies, r...)
	c.mu.Unlock()
}

// Requests returns recorded relay requests.
func (c *CPA) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Request(nil), c.requests...)
}

// ManagementRequests returns recorded management API requests.
func (c *CPA) ManagementRequests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Request(nil), c.management...)
}

// Set changes fields under the lock.
func (c *CPA) Set(f func(c *CPA)) {
	c.mu.Lock()
	f(c)
	c.mu.Unlock()
}

func (c *CPA) auth(r *http.Request, token string) bool {
	return token != "" && r.Header.Get("Authorization") == "Bearer "+token
}

func (c *CPA) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/_fake/healthz":
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/_fake/ratio_config":
		// Development only: a ratio table for the bridge's price_url.
		if !c.Drift {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, RatioTable)
	case r.URL.Path == "/_fake/credential":
		// Development control (standalone only): change the credential the
		// management API reports, e.g. {"requires_sign_in":true}.
		if !c.Drift || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		var err error
		c.Set(func(c *CPA) {
			next := c.Credential
			if err = json.Unmarshal(body, &next); err == nil {
				next.AuthIndex, next.ID, next.Provider = c.Credential.AuthIndex, c.Credential.ID, c.Credential.Provider
				c.Credential = next
			}
		})
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(r.URL.Path, "/v8/management/") || strings.HasPrefix(r.URL.Path, "/v0/management/"):
		c.manage(w, r)
	case r.URL.Path == "/v1/models":
		if !c.auth(r, c.Key) {
			writeJSON(w, 401, map[string]any{"error": "bad key"})
			return
		}
		data := []map[string]any{}
		for _, m := range c.Models {
			data = append(data, map[string]any{"id": m, "object": "model"})
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": data})
	default:
		c.relay(w, r)
	}
}

// manage serves the management API endpoints the bridge uses.
func (c *CPA) manage(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	c.mu.Lock()
	c.management = append(c.management, Request{Method: r.Method, Path: r.URL.RequestURI(), Header: r.Header.Clone(), Body: body})
	key, status, cred := c.ManagementKey, c.ManagementStatus, c.Credential
	c.mu.Unlock()
	if key == "" {
		// CPA without management.secret-key serves no management API.
		http.NotFound(w, r)
		return
	}
	if !c.auth(r, key) {
		writeJSON(w, 401, map[string]any{"error": "invalid management key"})
		return
	}
	if status != 0 && status != 200 {
		writeJSON(w, status, map[string]any{"error": "management API unavailable"})
		return
	}
	switch {
	case r.URL.Path == "/v8/management/credentials" && r.Method == http.MethodGet:
		files := []Credential{}
		if q := r.URL.Query().Get("auth_index"); q == "" || q == cred.AuthIndex {
			files = append(files, cred)
		}
		writeJSON(w, 200, map[string]any{"files": files})
	case r.URL.Path == "/v8/management/routing/cooldown/reset" && r.Method == http.MethodPost:
		if gjson.GetBytes(body, "auth_index").String() != cred.AuthIndex {
			writeJSON(w, 404, map[string]any{"error": "credential not found"})
			return
		}
		c.Set(func(c *CPA) {
			c.CooldownResets++
			if !c.Credential.Disabled {
				c.Credential.Unavailable, c.Credential.QuotaBlocked, c.Credential.NextRetryAfter = false, false, nil
			}
		})
		writeJSON(w, 200, map[string]any{"status": "ok"})
	default:
		http.NotFound(w, r)
	}
}

// rollover resets a window whose reset has passed (Drift mode only). The
// caller holds the lock.
func (c *CPA) rollover(now time.Time) {
	if !c.Drift {
		return
	}
	for !c.FiveReset.After(now) {
		c.FiveReset = c.FiveReset.Add(5 * time.Hour)
		c.FiveUsed = 0
	}
	for !c.WeekReset.After(now) {
		c.WeekReset = c.WeekReset.Add(7 * 24 * time.Hour)
		c.WeekUsed = 0
	}
}

// cost is a rough upstream price of a usage (Opus list prices), in USD.
func (u Usage) cost() float64 {
	return (float64(u.Input)*15 + float64(u.Output)*75 + float64(u.CacheRead)*1.5 + float64(u.CacheWrite)*18.75) / 1e6
}

// rateLimitHeaders are the headers a Claude subscription response carries:
// the unified limit's overall and per-window status, utilization (a
// fraction) and reset (Unix seconds), the representative claim, overage
// state, the organization and a request id. The caller holds the lock.
func (c *CPA) rateLimitHeaders(h http.Header, now time.Time) {
	windowStatus := func(used float64) string {
		switch {
		case used >= 100:
			return "rejected"
		case used >= 80:
			return "allowed_warning"
		}
		return "allowed"
	}
	five, week := windowStatus(c.FiveUsed), windowStatus(c.WeekUsed)
	status, claim, reset := five, "five_hour", c.FiveReset
	if c.WeekUsed > c.FiveUsed || week == "rejected" {
		status, claim, reset = week, "seven_day", c.WeekReset
	}
	if five == "rejected" {
		status, claim, reset = five, "five_hour", c.FiveReset
	}
	h.Set("anthropic-ratelimit-unified-status", status)
	h.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(reset.Unix(), 10))
	h.Set("anthropic-ratelimit-unified-representative-claim", claim)
	h.Set("anthropic-ratelimit-unified-fallback-percentage", "0.5")
	h.Set("anthropic-ratelimit-unified-5h-status", five)
	h.Set("anthropic-ratelimit-unified-5h-utilization", strconv.FormatFloat(min(c.FiveUsed, 100)/100, 'f', 4, 64))
	h.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(c.FiveReset.Unix(), 10))
	h.Set("anthropic-ratelimit-unified-7d-status", week)
	h.Set("anthropic-ratelimit-unified-7d-utilization", strconv.FormatFloat(min(c.WeekUsed, 100)/100, 'f', 4, 64))
	h.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(c.WeekReset.Unix(), 10))
	h.Set("anthropic-ratelimit-unified-overage-status", "rejected")
	h.Set("anthropic-ratelimit-unified-overage-disabled-reason", "org_level_disabled")
	h.Set("anthropic-organization-id", c.OrganizationID)
	h.Set("request-id", fmt.Sprintf("req_fake%d", now.UnixNano()))
}

// account records a successful call's usage (Drift mode). The caller holds
// the lock.
func (c *CPA) account(u Usage) {
	if !c.Drift {
		return
	}
	cost := u.cost()
	if c.FiveTotal > 0 {
		c.FiveUsed = min(100, c.FiveUsed+cost/c.FiveTotal*100)
	}
	if c.WeekTotal > 0 {
		c.WeekUsed = min(100, c.WeekUsed+cost/c.WeekTotal*100)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (c *CPA) relay(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.requests = append(c.requests, Request{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
	var forced *Reply
	if len(c.replies) > 0 {
		forced = &c.replies[0]
		c.replies = c.replies[1:]
	}
	u := c.Usage
	if c.Drift {
		// Vary the usage between 0.5× and 2× so the demo data is not flat.
		f := 0.5 + rand.Float64()*1.5 //nolint:gosec // demo data
		u = Usage{Input: int64(float64(u.Input) * f), Output: int64(float64(u.Output) * f),
			CacheRead: int64(float64(u.CacheRead) * f), CacheWrite: int64(float64(u.CacheWrite) * f)}
	}
	now := time.Now().UTC()
	c.rollover(now)
	cooling := c.Credential.cooling(now)
	if forced == nil && !cooling && r.URL.Path == "/v1/messages" {
		c.account(u)
	}
	delay := c.Delay
	if !cooling {
		c.rateLimitHeaders(w.Header(), now)
	}
	c.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if !c.auth(r, c.Key) {
		writeJSON(w, 401, map[string]any{"error": map[string]any{"message": "invalid key"}})
		return
	}
	if cooling && forced == nil {
		// CPA refuses on its own when its only credential is out of
		// rotation; no upstream headers come back.
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": "auth_unavailable",
			"message": "no auth available for provider claude"}})
		return
	}
	if forced != nil {
		for k, v := range forced.Header {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(forced.Status)
		_, _ = io.WriteString(w, forced.Body)
		return
	}
	model := gjson.GetBytes(body, "model").String()
	stream := gjson.GetBytes(body, "stream").Bool()
	if r.URL.Path == "/v1/messages" {
		switch {
		case strings.Contains(string(body), RefuseStreamMarker):
			c.refuseInResponse(w, model, stream, u)
			return
		case strings.Contains(string(body), RefuseMarker):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, RefusalBody("cyber", "fake refusal"))
			return
		}
	}
	switch r.URL.Path {
	case "/v1/messages/count_tokens":
		writeJSON(w, 200, map[string]any{"input_tokens": 42})
	case "/v1/messages":
		usage := map[string]any{"input_tokens": u.Input, "cache_read_input_tokens": u.CacheRead,
			"cache_creation_input_tokens": u.CacheWrite, "output_tokens": u.Output}
		if !stream {
			writeJSON(w, 200, map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": model,
				"content": []map[string]any{{"type": "text", "text": "hi"}}, "stop_reason": "end_turn", "usage": usage})
			return
		}
		sse(w, []string{
			event("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "type": "message",
				"role": "assistant", "model": model, "content": []any{}, "usage": map[string]any{"input_tokens": u.Input,
					"cache_read_input_tokens": u.CacheRead, "cache_creation_input_tokens": u.CacheWrite, "output_tokens": 1}}}),
			event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
			event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "hi"}}),
			event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
			event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"},
				"usage": map[string]any{"output_tokens": u.Output}}),
			event("message_stop", map[string]any{"type": "message_stop"}),
		})
	default:
		http.NotFound(w, r)
	}
}

func event(name string, v any) string {
	raw, _ := json.Marshal(v)
	return fmt.Sprintf("event: %s\ndata: %s\n\n", name, raw)
}

func sse(w http.ResponseWriter, events []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	f, _ := w.(http.Flusher)
	for _, e := range events {
		_, _ = io.WriteString(w, e)
		if f != nil {
			f.Flush()
		}
	}
}

// RatioTable is the ratio table served at /_fake/ratio_config in Drift mode
// (the same shape as the price_url source; it covers the fake's models).
const RatioTable = `{"success":true,"data":{
	"model_ratio":{"claude-opus-4-8":2.5,"claude-sonnet-4.6":1.5},
	"completion_ratio":{"claude-opus-4-8":5,"claude-sonnet-4.6":5},
	"cache_ratio":{"claude-opus-4-8":0.1,"claude-sonnet-4.6":0.1},
	"create_cache_ratio":{"claude-opus-4-8":1.25,"claude-sonnet-4.6":1.25}}}`

// Refusal markers: a /v1/messages body containing RefuseMarker gets the
// CPA safeguard error (400); one containing RefuseStreamMarker gets an answer
// that ends with stop_reason "refusal" (inside the stream when streaming).
// RefuseStreamMarker contains RefuseMarker, so it is checked first.
const (
	RefuseMarker       = "fakecpa:refuse"
	RefuseStreamMarker = "fakecpa:refuse-stream"
)

// RefusalBody is the CPA safeguard error body.
func RefusalBody(category, reason string) string {
	raw, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
		"message": "claude refusal (" + category + "): " + reason}})
	return string(raw)
}

func (c *CPA) refuseInResponse(w http.ResponseWriter, model string, stream bool, u Usage) {
	details := map[string]any{"type": "refusal", "category": "cyber", "explanation": "fake refusal"}
	if !stream {
		writeJSON(w, 200, map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": model,
			"content": []map[string]any{}, "stop_reason": "refusal", "stop_details": details,
			"usage": map[string]any{"input_tokens": u.Input, "output_tokens": 1}})
		return
	}
	sse(w, []string{
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "type": "message",
			"role": "assistant", "model": model, "content": []any{}, "usage": map[string]any{"input_tokens": u.Input,
				"cache_read_input_tokens": u.CacheRead, "cache_creation_input_tokens": u.CacheWrite, "output_tokens": 1}}}),
		event("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
		event("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "Sure, "}}),
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
		event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "refusal", "stop_details": details},
			"usage": map[string]any{"output_tokens": 3}}),
		event("message_stop", map[string]any{"type": "message_stop"}),
	})
}

// Contains reports whether any recorded request path contains s.
func (c *CPA) Contains(s string) bool {
	for _, r := range c.Requests() {
		if strings.Contains(r.Path, s) {
			return true
		}
	}
	return false
}
