// Package health reads each account's credential health from its CPA
// management API, decides whether an upstream error is the account's own
// fault, and probes accounts that CPA cooled while the bridge still sees
// headroom.
//
// Account-problem rules (reviewed in the release report):
//
//  1. Confirmed account problem — the account is marked in error, never
//     retried on, and admins are notified:
//     a. the management API reports requires_sign_in, or a refresh_error
//     with status "error";
//     b. the management API reports disabled with status_message
//     "tos_violation" (the upstream banned the account);
//     c. an upstream 401/403 that the management API confirms (rule a or b,
//     or the credential is unavailable with a refresh error); without a
//     management key, two 401/403 answers within ten minutes.
//  2. Never an account problem on its own: 429, 5xx, 529, timeouts, 400
//     and CPA's own refusals (auth_unavailable, model_cooldown). These cool
//     the account for a while as before.
//  3. An account CPA cooled or blocked while the bridge's estimate still
//     has headroom and the credential has no sign-in or refresh problem is
//     probed with the probe model (rate-limited per account). CPA's cooldown
//     is reset first, because a cooling credential is never tried; a probe
//     that succeeds lifts the bridge's own cooldown, a failed one leaves CPA
//     to cool the credential again from the upstream error.
//  4. A credential an operator disabled in CPA is never lifted.
package health

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sketchain/oxalate-bridge/backend/internal/cpa"
	"github.com/sketchain/oxalate-bridge/backend/internal/db/sqlc"
	"github.com/sketchain/oxalate-bridge/backend/internal/events"
	"github.com/sketchain/oxalate-bridge/backend/internal/router"
	"github.com/sketchain/oxalate-bridge/backend/internal/rstate"
	"github.com/sketchain/oxalate-bridge/backend/internal/store"
)

// ErrorPrefix starts the error reason of accounts marked by a credential
// check, so a later clean check can lift the mark again.
const ErrorPrefix = "credential: "

// Health is an account's credential health as its CPA management API last
// reported it.
type Health struct {
	CheckedAt time.Time `json:"checked_at"`
	// Error is why the management API could not be read; the fields below
	// then keep their last known values.
	Error          string            `json:"error,omitempty"`
	Found          bool              `json:"found"`
	AuthIndex      string            `json:"auth_index,omitempty"`
	Status         string            `json:"status,omitempty"`
	StatusMessage  string            `json:"status_message,omitempty"`
	Disabled       bool              `json:"disabled"`
	Unavailable    bool              `json:"unavailable"`
	NextRetryAfter *time.Time        `json:"next_retry_after,omitempty"`
	RequiresSignIn bool              `json:"requires_sign_in"`
	RefreshError   *cpa.RefreshError `json:"refresh_error,omitempty"`
	QuotaBlocked   bool              `json:"quota_blocked"`
}

// Problem is the confirmed account problem the health shows, "" for none:
// sign_in, refresh or banned.
func (h *Health) Problem() string {
	if h == nil || !h.Found {
		return ""
	}
	switch {
	case h.RequiresSignIn:
		return "sign_in"
	case h.Disabled && h.StatusMessage == "tos_violation":
		return "banned"
	case h.RefreshError != nil && h.Status == "error":
		return "refresh"
	}
	return ""
}

// Cooling reports whether CPA keeps the credential out of rotation for now
// without an account problem: unavailable, waiting for a retry time or
// quota-blocked. Disabled credentials are not cooling.
func (h *Health) Cooling(now time.Time) bool {
	if h == nil || !h.Found || h.Disabled {
		return false
	}
	return h.Unavailable || h.QuotaBlocked || (h.NextRetryAfter != nil && h.NextRetryAfter.After(now))
}

// Describe is a short reason for an account-problem mark.
func (h *Health) Describe() string {
	switch h.Problem() {
	case "sign_in":
		return "CPA reports the credential needs a new sign-in"
	case "banned":
		return "CPA reports the credential was disabled for a terms violation"
	case "refresh":
		msg := h.RefreshError.Message
		if msg == "" {
			msg = h.RefreshError.Code
		}
		return "CPA reports the token refresh failed: " + truncate(msg, 160)
	}
	return ""
}

// Service checks and probes accounts.
type Service struct {
	St    *rstate.State
	Store *store.Store
	Cat   *router.Catalog
	R     *router.Router
	CPA   *cpa.Client
	Hub   *events.Hub
	Log   *slog.Logger
	// HTTP sends probe requests through the business-key path.
	HTTP *http.Client
	// OnAccountError reloads the catalog after a mark changes.
	OnAccountError func()
	Now            func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) key(id uuid.UUID) string { return s.St.Key("health", id.String()) }

// Get returns an account's stored health, nil when it was never read.
func (s *Service) Get(ctx context.Context, id uuid.UUID) *Health {
	raw, err := s.St.R.Get(ctx, s.key(id)).Bytes()
	if err != nil {
		return nil
	}
	var h Health
	if json.Unmarshal(raw, &h) != nil {
		return nil
	}
	return &h
}

// GetMany returns the stored health of several accounts.
func (s *Service) GetMany(ctx context.Context, ids []uuid.UUID) map[uuid.UUID]*Health {
	out := map[uuid.UUID]*Health{}
	if len(ids) == 0 {
		return out
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = s.key(id)
	}
	vals, err := s.St.R.MGet(ctx, keys...).Result()
	if err != nil {
		return out
	}
	for i, v := range vals {
		str, ok := v.(string)
		if !ok {
			continue
		}
		var h Health
		if json.Unmarshal([]byte(str), &h) == nil {
			out[ids[i]] = &h
		}
	}
	return out
}

// audit records one call made with an account's management key.
func (s *Service) audit(ctx context.Context, id uuid.UUID, method, path, reason string, operator *uuid.UUID, err error) {
	status, msg := int32(200), ""
	if err != nil {
		status, msg = 0, truncate(err.Error(), 300)
		var he *cpa.HTTPError
		if errors.As(err, &he) {
			status = int32(he.Status)
		}
	}
	if aerr := s.Store.Q.InsertManagementKeyUse(ctx, sqlc.InsertManagementKeyUseParams{ID: uuid.New(), AccountID: id, Method: method,
		Path: path, Reason: reason, StatusCode: status, Error: msg, OperatorID: operator}); aerr != nil {
		s.Log.Warn("audit management key use", "account", id, "err", aerr)
	}
}

// Inspect reads one credential's health with a management key without
// storing it; the call is audited under id (uuid.Nil for a dry run before
// the account exists). prev keeps the last known fields when the call fails.
func (s *Service) Inspect(ctx context.Context, id uuid.UUID, baseURL, key, authIndex, reason string, operator *uuid.UUID, prev *Health) Health {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	files, err := s.CPA.Credentials(cctx, baseURL, key, authIndex)
	cancel()
	s.audit(ctx, id, http.MethodGet, cpa.CredentialsPath, reason, operator, err)
	h := Health{CheckedAt: s.now()}
	if prev != nil {
		h = *prev
		h.CheckedAt = s.now()
	}
	if err != nil {
		h.Error = truncate(err.Error(), 300)
		return h
	}
	c, ok := pick(files, authIndex)
	if !ok {
		return Health{CheckedAt: h.CheckedAt, Error: "the management API lists no matching Claude credential"}
	}
	return Health{CheckedAt: h.CheckedAt, Found: true, AuthIndex: c.AuthIndex, Status: c.Status, StatusMessage: c.StatusMessage,
		Disabled: c.Disabled, Unavailable: c.Unavailable, NextRetryAfter: c.NextRetryAfter, RequiresSignIn: c.RequiresSignIn,
		RefreshError: c.RefreshError, QuotaBlocked: c.QuotaBlocked}
}

// Check reads an account's credential health now and stores it. reason
// and operator go to the audit log. It returns nil without a management
// key.
func (s *Service) Check(ctx context.Context, a *router.Account, reason string, operator *uuid.UUID) *Health {
	if !a.HasManagementKey() {
		return nil
	}
	h := s.Inspect(ctx, a.ID, a.BaseURL, a.ManagementKey, a.AuthIndex, reason, operator, s.Get(ctx, a.ID))
	if h.Found && a.AuthIndex == "" && h.AuthIndex != "" {
		if err := s.Store.Q.SetAccountAuthIndex(ctx, sqlc.SetAccountAuthIndexParams{ID: a.ID, AuthIndex: h.AuthIndex}); err != nil {
			s.Log.Warn("store auth index", "account", a.ID, "err", err)
		}
	}
	s.Save(ctx, a.ID, &h)
	return &h
}

// Forget drops an account's stored health (its management key was removed).
func (s *Service) Forget(ctx context.Context, id uuid.UUID) {
	_ = s.St.R.Del(ctx, s.key(id)).Err()
}

// Save stores an account's health.
func (s *Service) Save(ctx context.Context, id uuid.UUID, h *Health) {
	raw, _ := json.Marshal(h)
	if err := s.St.R.Set(ctx, s.key(id), raw, 0).Err(); err != nil {
		s.Log.Warn("store credential health", "account", id, "err", err)
	}
}

// pick is the credential an account stands for: the one with its auth
// index, else the instance's only Claude credential (one CPA, one account).
func pick(files []cpa.Credential, authIndex string) (cpa.Credential, bool) {
	if authIndex != "" {
		for _, f := range files {
			if f.AuthIndex == authIndex {
				return f, true
			}
		}
		return cpa.Credential{}, false
	}
	var found []cpa.Credential
	for _, f := range files {
		if strings.EqualFold(f.Provider, "claude") {
			found = append(found, f)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return cpa.Credential{}, false
}

// Apply acts on a fresh health: it marks the account in error on a
// confirmed problem and lifts a mark of its own once the problem is gone.
func (s *Service) Apply(ctx context.Context, a *router.Account, h *Health) {
	if h == nil || h.Error != "" {
		return
	}
	if problem := h.Problem(); problem != "" {
		if !a.Error {
			s.MarkError(ctx, a, ErrorPrefix+h.Describe())
		}
		return
	}
	if a.Error && strings.HasPrefix(a.ErrorReason, ErrorPrefix) {
		if err := s.Store.InTx(ctx, func(tx *store.Tx) error {
			if err := tx.Q.ClearAccountError(ctx, a.ID); err != nil {
				return err
			}
			return tx.RoutingChanged(ctx)
		}); err != nil {
			s.Log.Error("clear account error", "account", a.ID, "err", err)
			return
		}
		_ = s.St.ClearCooldown(ctx, a.ID)
		s.Log.Info("account credential recovered", "account", a.ID)
		if s.OnAccountError != nil {
			s.OnAccountError()
		}
	}
}

// MarkError takes an account out of routing with a reason.
func (s *Service) MarkError(ctx context.Context, a *router.Account, reason string) {
	now := s.now()
	_ = s.St.SetCooldown(ctx, a.ID, now.Add(10*time.Minute), "error: "+reason, now)
	if err := s.Store.InTx(ctx, func(tx *store.Tx) error {
		if err := tx.Q.SetAccountError(ctx, sqlc.SetAccountErrorParams{ID: a.ID, ErrorReason: truncate(reason, 500)}); err != nil {
			return err
		}
		return tx.RoutingChanged(ctx)
	}); err != nil {
		s.Log.Error("mark account error", "account", a.ID, "err", err)
	}
	if s.OnAccountError != nil {
		s.OnAccountError()
	}
}

// Poll reads the credential health of every enabled account with a
// management key and applies it (leader task).
func (s *Service) Poll(ctx context.Context) error {
	for _, a := range s.Cat.Accounts() {
		if !a.Enabled || !a.HasManagementKey() {
			continue
		}
		h := s.Check(ctx, a, "credential_poll", nil)
		s.Apply(ctx, a, h)
		if s.Hub != nil {
			s.Hub.Publish(ctx, "account_health", map[string]any{"account_id": a.ID, "health": h})
		}
	}
	return nil
}

// Verdict is the outcome of judging an upstream auth error.
type Verdict struct {
	// Confirmed is true when the error is the account's own fault.
	Confirmed bool
	Reason    string
}

// JudgeAuthError decides whether an upstream 401/403 on an account is the
// account's own fault (rule 1c): the management API confirms it when the
// account has a key; otherwise a second 401/403 within ten minutes does.
func (s *Service) JudgeAuthError(ctx context.Context, a *router.Account, status int, body []byte) Verdict {
	base := fmt.Sprintf("upstream %d: %s", status, truncate(string(body), 200))
	if a.HasManagementKey() {
		h := s.Check(ctx, a, "auth_error_check", nil)
		if h != nil && h.Error == "" {
			if problem := h.Problem(); problem != "" {
				return Verdict{Confirmed: true, Reason: ErrorPrefix + h.Describe()}
			}
			if h.Unavailable && h.RefreshError != nil {
				return Verdict{Confirmed: true, Reason: ErrorPrefix + "CPA reports the credential unavailable after a refresh error; " + base}
			}
			return Verdict{Reason: base + " (the management API shows the credential healthy)"}
		}
		// The management API could not be read: fall back to the strike rule.
	}
	key := s.St.Key("authstrike", a.ID.String())
	n, err := s.St.R.Incr(ctx, key).Result()
	if err != nil {
		return Verdict{Reason: base}
	}
	if n == 1 {
		_ = s.St.R.Expire(ctx, key, 10*time.Minute).Err()
	}
	if n >= 2 {
		_ = s.St.R.Del(ctx, key).Err()
		return Verdict{Confirmed: true, Reason: base + " (second 401/403 within 10 minutes)"}
	}
	return Verdict{Reason: base}
}

// CPARefusal reports whether an error body is CPA's own refusal to use a
// credential it cooled (not an upstream answer).
func CPARefusal(body []byte) bool {
	return bytes.Contains(body, []byte("auth_unavailable")) || bytes.Contains(body, []byte("model_cooldown"))
}

// Probe results.
type ProbeResult struct {
	ID         uuid.UUID `json:"id"`
	Model      string    `json:"model"`
	OK         bool      `json:"ok"`
	StatusCode int       `json:"status_code"`
	Error      string    `json:"error,omitempty"`
	LatencyMs  int       `json:"latency_ms"`
	Released   bool      `json:"released"`
	// Skipped says why no probe was sent.
	Skipped string `json:"skipped,omitempty"`
}

// MaybeProbe probes an account that CPA cooled while the bridge sees
// headroom (rule 3), at most once per probe interval. It never waits for
// the probe: trigger names what asked.
func (s *Service) MaybeProbe(a *router.Account, trigger string) {
	ctx := context.Background()
	if !a.Enabled || a.Error || !a.HasManagementKey() {
		return
	}
	interval := s.R.ProbeInterval(a)
	ok, err := s.St.R.SetNX(ctx, s.St.Key("probe", a.ID.String()), trigger, interval).Result()
	if err != nil || !ok {
		return
	}
	go func() {
		pctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = s.Probe(pctx, a, trigger, nil)
	}()
}

// TheoreticallyAvailable reports whether the bridge would route to the
// account: enabled, not in error, its estimate not used up and its
// credential without a sign-in or refresh problem.
func (s *Service) TheoreticallyAvailable(ctx context.Context, a *router.Account, h *Health) (bool, string) {
	if !a.Enabled || a.Error {
		return false, "account disabled or in error"
	}
	if h != nil && h.Problem() != "" {
		return false, "credential problem: " + h.Problem()
	}
	if h != nil && h.Disabled {
		return false, "disabled in CPA"
	}
	snap := s.Cat.Snapshot(a.ID)
	if snap != nil && snap.HasData {
		if exhausted, why := cpa.HardExhausted(snap.Account, s.now()); exhausted {
			return false, why
		}
	}
	return true, ""
}

// Probe resets CPA's cooldown of the account and sends one small request
// with the probe model through the business-key path. A success lifts the
// bridge's own cooldown. manual probes come from an admin (operator).
func (s *Service) Probe(ctx context.Context, a *router.Account, trigger string, operator *uuid.UUID) (ProbeResult, error) {
	model := s.R.ProbeModel(a)
	res := ProbeResult{ID: uuid.New(), Model: model}
	h := s.Get(ctx, a.ID)
	if h == nil && a.HasManagementKey() {
		h = s.Check(ctx, a, "probe_"+trigger, operator)
	}
	if ok, why := s.TheoreticallyAvailable(ctx, a, h); !ok && trigger != "manual" {
		res.Skipped = why
		return res, nil
	}
	if a.HasManagementKey() && h != nil && h.Found && h.AuthIndex != "" {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.CPA.ResetCooldown(cctx, a.BaseURL, a.ManagementKey, h.AuthIndex)
		cancel()
		s.audit(ctx, a.ID, http.MethodPost, cpa.CooldownResetPath, "probe_"+trigger, operator, err)
		if err != nil {
			s.Log.Warn("reset cpa cooldown", "account", a.ID, "err", err)
		}
	}
	start := time.Now()
	status, body, err := s.send(ctx, a, model)
	res.LatencyMs = int(time.Since(start).Milliseconds())
	res.StatusCode = status
	switch {
	case err != nil:
		res.Error = truncate(err.Error(), 300)
	case status/100 != 2:
		res.Error = truncate(string(body), 300)
	default:
		res.OK = true
	}
	if res.OK {
		_ = s.St.ClearCooldown(ctx, a.ID)
		_ = s.St.R.Del(ctx, s.St.Key("authstrike", a.ID.String())).Err()
		res.Released = true
	}
	if err := s.Store.Q.InsertAccountProbe(ctx, sqlc.InsertAccountProbeParams{ID: res.ID, AccountID: a.ID, Model: model, Trigger: trigger,
		Ok: res.OK, StatusCode: int32(res.StatusCode), Error: res.Error, LatencyMs: int32(res.LatencyMs), Released: res.Released}); err != nil {
		s.Log.Warn("record probe", "account", a.ID, "err", err)
	}
	s.Log.Info("account probe", "account", a.ID, "trigger", trigger, "model", model, "ok", res.OK, "status", res.StatusCode)
	if a.HasManagementKey() {
		s.Apply(ctx, a, s.Check(ctx, a, "probe_followup", operator))
	}
	return res, nil
}

// send posts a one-token message with the account's business key.
func (s *Service) send(ctx context.Context, a *router.Account, model string) (int, []byte, error) {
	payload, _ := json.Marshal(map[string]any{"model": model, "max_tokens": 1,
		"messages": []map[string]any{{"role": "user", "content": "ping"}}})
	target := strings.TrimRight(a.BaseURL, "/") + "/v1/messages"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.CPAKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	client := s.HTTP
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, body, nil
}

// ProbeCooled probes every account CPA cools while the bridge sees headroom
// (leader task; each account at most once per its probe interval).
func (s *Service) ProbeCooled(ctx context.Context) error {
	now := s.now()
	accounts := s.Cat.Accounts()
	ids := make([]uuid.UUID, len(accounts))
	for i, a := range accounts {
		ids[i] = a.ID
	}
	healths := s.GetMany(ctx, ids)
	for _, a := range accounts {
		h := healths[a.ID]
		if h == nil || !h.Cooling(now) {
			continue
		}
		if ok, _ := s.TheoreticallyAvailable(ctx, a, h); ok {
			s.MaybeProbe(a, "cpa_cooling")
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
