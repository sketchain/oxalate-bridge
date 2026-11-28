package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/oapi-codegen/nullable"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/sketchain/oxalate-bridge/backend/internal/db/sqlc"
	"github.com/sketchain/oxalate-bridge/backend/internal/health"
	"github.com/sketchain/oxalate-bridge/backend/internal/quota/ccbilling"
	"github.com/sketchain/oxalate-bridge/backend/internal/router"
)

// Window lengths of quota_report_windows.seconds.
const (
	seconds5h = 5 * 3600
	seconds7d = 7 * 24 * 3600
)

// maxSeriesPoints is where quota-series starts downsampling.
const maxSeriesPoints = 2000

func noManagementKey() error {
	return apiErr(http.StatusUnprocessableEntity, "no_management_key", "the account has no CPA management key")
}

// quotaErr maps estimator errors to API errors.
func quotaErr(err error) error {
	switch {
	case err == nil:
		return nil
	case ccbilling.IsInvalid(err):
		return badRequest(err.Error())
	case ccbilling.IsCalibrationNotFound(err):
		return notFound("calibration")
	}
	return err
}

// operatorID is the acting admin, nil for none (admin tokens act as their
// creator through the session user too).
func operatorID(ctx context.Context) *uuid.UUID {
	id := currentUser(ctx).ID
	if id == uuid.Nil {
		return nil
	}
	return &id
}

// healthOf renders a credential health.
func healthOf(h *health.Health, now time.Time) AccountHealth {
	out := AccountHealth{CheckedAt: h.CheckedAt.UTC(), Found: h.Found, Disabled: h.Disabled, Unavailable: h.Unavailable,
		RequiresSignIn: h.RequiresSignIn, QuotaBlocked: h.QuotaBlocked, Problem: AccountHealthProblem(h.Problem()),
		Cooling: h.Cooling(now), NextRetryAfter: nullTime(h.NextRetryAfter)}
	if h.Error != "" {
		e := h.Error
		out.Error = &e
	}
	if h.AuthIndex != "" {
		ai := h.AuthIndex
		out.AuthIndex = &ai
	}
	if h.Status != "" {
		st := h.Status
		out.Status = &st
	}
	if h.StatusMessage != "" {
		msg := h.StatusMessage
		out.StatusMessage = &msg
	}
	if h.RefreshError != nil {
		out.RefreshError = nullable.NewNullableWithValue(struct {
			Code       string `json:"code"`
			HttpStatus int    `json:"http_status"`
			Message    string `json:"message"`
		}{h.RefreshError.Code, h.RefreshError.HTTPStatus, h.RefreshError.Message})
	} else {
		out.RefreshError = nullable.NewNullNullable[struct {
			Code       string `json:"code"`
			HttpStatus int    `json:"http_status"`
			Message    string `json:"message"`
		}]()
	}
	return out
}

// catalogAccount returns the routing view of an existing account.
func (s *Server) catalogAccount(ctx context.Context, id uuid.UUID) (*router.Account, error) {
	if _, err := s.Store.Q.GetAccount(ctx, id); err != nil {
		return nil, mapDomainErr(err)
	}
	a, ok := s.Cat.Account(id)
	if !ok {
		s.reloadCatalog(ctx)
		if a, ok = s.Cat.Account(id); !ok {
			return nil, notFound("account")
		}
	}
	return a, nil
}

func excludedOf(e ccbilling.ExcludedCost) QuotaExcludedCost {
	out := QuotaExcludedCost{Usd: e.USD, Requests: e.Requests, UnpricedModels: e.UnpricedModels, VoidedSegments: e.VoidedSegments}
	if out.Usd == nil {
		out.Usd = map[string]float64{}
	}
	if out.Requests == nil {
		out.Requests = map[string]int64{}
	}
	if out.UnpricedModels == nil {
		out.UnpricedModels = map[string]int64{}
	}
	if out.VoidedSegments == nil {
		out.VoidedSegments = map[string]int64{}
	}
	return out
}

// AdminGetAccountEstimate implements GET /admin/accounts/{accountId}/estimate.
func (s *Server) AdminGetAccountEstimate(ctx context.Context, req AdminGetAccountEstimateRequestObject) (AdminGetAccountEstimateResponseObject, error) {
	if _, err := s.Store.Q.GetAccount(ctx, req.AccountId); err != nil {
		return nil, mapDomainErr(err)
	}
	q, at, ok, err := ccbilling.ReadEstimate(ctx, s.Quota.DB, req.AccountId.String())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, notFound("quota estimate")
	}
	detail, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	return AdminGetAccountEstimate200JSONResponse{AccountId: req.AccountId, Tier: q.Tier, State: q.State, Basis: q.Estimate.Basis,
		K: nullFloat(q.K), KAuto: nullFloat(q.KAuto), KSource: q.KSource, TotalsFrom: q.TotalsFrom, SafetyFactor: q.SafetyFactor,
		Used5h: q.FiveHour.UsedPercent, Reset5h: nullTime(q.FiveHour.ResetAt), Used7d: q.Week.UsedPercent, Reset7d: nullTime(q.Week.ResetAt),
		FiveHourTotalUsd: q.FiveHour.TotalUSD, WeeklyTotalUsd: q.Week.TotalUSD, RemainingFiveHourUsd: q.FiveHour.RemainingUSD,
		RemainingWeekUsd: q.Week.RemainingUSD, CleanBlocks: q.Estimate.CleanBlocks, TotalBlocks: q.Estimate.TotalBlocks,
		ColdStartBlocks: q.Estimate.ColdStartBlocks, Segments: q.Estimate.Segments, ExcludedSegments: q.Estimate.ExcludedSegments,
		VoidedSegments: q.Estimate.VoidedSegments, Ratio: q.Estimate.Ratio, ObservedAt: nullTime(q.ObservedAt), EstimatedAt: at.UTC(),
		Excluded: excludedOf(q.Excluded), Detail: detail}, nil
}

// AdminGetAccountKTrend implements GET /admin/accounts/{accountId}/k-trend.
func (s *Server) AdminGetAccountKTrend(ctx context.Context, req AdminGetAccountKTrendRequestObject) (AdminGetAccountKTrendResponseObject, error) {
	days := 30
	if req.Params.Days != nil {
		days = *req.Params.Days
	}
	if days < 1 || days > 365 {
		return nil, badRequest("days must be within 1..365")
	}
	if _, err := s.Store.Q.GetAccount(ctx, req.AccountId); err != nil {
		return nil, mapDomainErr(err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	rows, err := s.Store.Q.ListQuotaKTrend(ctx, sqlc.ListQuotaKTrendParams{AccountID: req.AccountId, Since: today.AddDate(0, 0, -(days - 1))})
	if err != nil {
		return nil, err
	}
	items := make([]KTrendDay, len(rows))
	for i, r := range rows {
		items[i] = KTrendDay{Day: openapi_types.Date{Time: r.Day}, Gain5h: r.Gain5h, Gain7d: r.Gain7d, K: nullFloat(r.K),
			Segments: int(r.Segments), ExcludedSegments: int(r.ExcludedSegments), CostUsd: r.CostUsd, Gain: r.Gain,
			UpdatedAt: r.UpdatedAt.UTC()}
	}
	return AdminGetAccountKTrend200JSONResponse{Days: days, Items: items}, nil
}

func nsTime(ns int64) *time.Time {
	if ns <= 0 {
		return nil
	}
	t := time.Unix(0, ns).UTC()
	return &t
}

// AdminGetAccountQuotaSeries implements GET /admin/accounts/{accountId}/quota-series.
func (s *Server) AdminGetAccountQuotaSeries(ctx context.Context, req AdminGetAccountQuotaSeriesRequestObject) (AdminGetAccountQuotaSeriesResponseObject, error) {
	p := req.Params
	var seconds int64
	def := 7 * 24 * time.Hour
	switch p.Window {
	case AdminGetAccountQuotaSeriesParamsWindowN5h:
		seconds = seconds5h
	case AdminGetAccountQuotaSeriesParamsWindowN7d:
		seconds, def = seconds7d, 30*24*time.Hour
	default:
		return nil, badRequest("window must be 5h or 7d")
	}
	to := time.Now().UTC()
	if p.To != nil {
		to = p.To.UTC()
	}
	from := to.Add(-def)
	if p.From != nil {
		from = p.From.UTC()
	}
	if !to.After(from) {
		return nil, badRequest("to must be after from")
	}
	if to.Sub(from) > 400*24*time.Hour {
		return nil, badRequest("range too large (max 400 days)")
	}
	if _, err := s.Store.Q.GetAccount(ctx, req.AccountId); err != nil {
		return nil, mapDomainErr(err)
	}
	fromNs, toNs := from.UnixNano(), to.UnixNano()
	total, err := s.Store.Q.CountQuotaWindowPoints(ctx, sqlc.CountQuotaWindowPointsParams{AccountID: req.AccountId, Seconds: seconds,
		FromNs: fromNs, ToNs: toNs})
	if err != nil {
		return nil, err
	}
	out := QuotaSeries{Window: QuotaSeriesWindow(p.Window), From: from, To: to, TotalPoints: total, Items: []QuotaPoint{},
		BucketSeconds: nullable.NewNullNullable[int64]()}
	var points []sqlc.ListQuotaWindowPointsRow
	if total > maxSeriesPoints {
		width := (toNs - fromNs + maxSeriesPoints - 1) / maxSeriesPoints
		rows, err := s.Store.Q.ListQuotaWindowPointsBucketed(ctx, sqlc.ListQuotaWindowPointsBucketedParams{AccountID: req.AccountId,
			Seconds: seconds, FromNs: fromNs, ToNs: toNs, WidthNs: width})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			points = append(points, sqlc.ListQuotaWindowPointsRow{AtNs: r.AtNs, UsedPercent: r.UsedPercent, ResetNs: r.ResetNs})
		}
		out.Downsampled = true
		out.BucketSeconds = nullable.NewNullableWithValue(max(width/int64(time.Second), 1))
	} else {
		points, err = s.Store.Q.ListQuotaWindowPoints(ctx, sqlc.ListQuotaWindowPointsParams{AccountID: req.AccountId, Seconds: seconds,
			FromNs: fromNs, ToNs: toNs})
		if err != nil {
			return nil, err
		}
	}
	for _, pt := range points {
		out.Items = append(out.Items, QuotaPoint{At: time.Unix(0, pt.AtNs).UTC(), UsedPercent: pt.UsedPercent, ResetAt: nullTime(nsTime(pt.ResetNs))})
	}
	return AdminGetAccountQuotaSeries200JSONResponse(out), nil
}

// AdminCheckAccountCredential implements POST /admin/accounts/{accountId}/credential-check.
func (s *Server) AdminCheckAccountCredential(ctx context.Context, req AdminCheckAccountCredentialRequestObject) (AdminCheckAccountCredentialResponseObject, error) {
	a, err := s.catalogAccount(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	if !a.HasManagementKey() {
		return nil, noManagementKey()
	}
	h := s.Health.Check(ctx, a, "manual_check", operatorID(ctx))
	s.Health.Apply(ctx, a, h)
	s.audit(ctx, "account.credential_check", "account", a.ID.String(), nil, map[string]any{"problem": h.Problem(), "error": h.Error})
	return AdminCheckAccountCredential200JSONResponse(healthOf(h, time.Now().UTC())), nil
}

// AdminProbeAccount implements POST /admin/accounts/{accountId}/probe.
func (s *Server) AdminProbeAccount(ctx context.Context, req AdminProbeAccountRequestObject) (AdminProbeAccountResponseObject, error) {
	a, err := s.catalogAccount(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res, err := s.Health.Probe(pctx, a, "manual", operatorID(ctx))
	if err != nil {
		return nil, err
	}
	s.audit(ctx, "account.probe", "account", a.ID.String(), nil, map[string]any{"model": res.Model, "ok": res.OK, "status": res.StatusCode})
	out := AccountProbe{Id: res.ID, Model: res.Model, Trigger: "manual", Ok: res.OK, StatusCode: res.StatusCode, Error: res.Error,
		LatencyMs: res.LatencyMs, Released: res.Released, CreatedAt: time.Now().UTC()}
	if res.Skipped != "" {
		sk := res.Skipped
		out.Skipped = &sk
	}
	return AdminProbeAccount200JSONResponse(out), nil
}

func listLimit(p *int) int32 {
	if p == nil || *p < 1 {
		return 50
	}
	return int32(min(*p, 200))
}

// AdminListAccountProbes implements GET /admin/accounts/{accountId}/probes.
func (s *Server) AdminListAccountProbes(ctx context.Context, req AdminListAccountProbesRequestObject) (AdminListAccountProbesResponseObject, error) {
	if _, err := s.Store.Q.GetAccount(ctx, req.AccountId); err != nil {
		return nil, mapDomainErr(err)
	}
	rows, err := s.Store.Q.ListAccountProbes(ctx, sqlc.ListAccountProbesParams{AccountID: req.AccountId, Limit: listLimit(req.Params.Limit)})
	if err != nil {
		return nil, err
	}
	items := make([]AccountProbe, len(rows))
	for i, r := range rows {
		items[i] = AccountProbe{Id: r.ID, Model: r.Model, Trigger: r.Trigger, Ok: r.Ok, StatusCode: int(r.StatusCode), Error: r.Error,
			LatencyMs: int(r.LatencyMs), Released: r.Released, CreatedAt: r.CreatedAt.UTC()}
	}
	return AdminListAccountProbes200JSONResponse{Items: items}, nil
}

// AdminListManagementKeyUses implements GET /admin/accounts/{accountId}/management-uses.
func (s *Server) AdminListManagementKeyUses(ctx context.Context, req AdminListManagementKeyUsesRequestObject) (AdminListManagementKeyUsesResponseObject, error) {
	if _, err := s.Store.Q.GetAccount(ctx, req.AccountId); err != nil {
		return nil, mapDomainErr(err)
	}
	rows, err := s.Store.Q.ListManagementKeyUses(ctx, sqlc.ListManagementKeyUsesParams{AccountID: req.AccountId, Limit: listLimit(req.Params.Limit)})
	if err != nil {
		return nil, err
	}
	items := make([]ManagementKeyUse, len(rows))
	for i, r := range rows {
		items[i] = ManagementKeyUse{Id: r.ID, Method: r.Method, Path: r.Path, Reason: r.Reason, StatusCode: int(r.StatusCode),
			Error: r.Error, OperatorId: nullUUID(r.OperatorID), CreatedAt: r.CreatedAt.UTC()}
	}
	return AdminListManagementKeyUses200JSONResponse{Items: items}, nil
}

// AdminRebuildQuota implements POST /admin/quota/rebuild.
func (s *Server) AdminRebuildQuota(ctx context.Context, _ AdminRebuildQuotaRequestObject) (AdminRebuildQuotaResponseObject, error) {
	if err := s.Quota.Rebuild(ctx, 20*time.Second); err != nil {
		return nil, quotaErr(err)
	}
	s.audit(ctx, "quota.rebuild", "quota", "estimator", nil, nil)
	return AdminRebuildQuota204Response{}, nil
}

// AdminGetQuotaWeights implements GET /admin/quota/weights.
func (s *Server) AdminGetQuotaWeights(ctx context.Context, _ AdminGetQuotaWeightsRequestObject) (AdminGetQuotaWeightsResponseObject, error) {
	w, ok, err := ccbilling.ReadWeights(ctx, s.Quota.DB)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	return AdminGetQuotaWeights200JSONResponse{Stored: ok, Weights: raw}, nil
}

// AdminListQuotaCalibrations implements GET /admin/quota/calibrations.
func (s *Server) AdminListQuotaCalibrations(ctx context.Context, _ AdminListQuotaCalibrationsRequestObject) (AdminListQuotaCalibrationsResponseObject, error) {
	list, err := ccbilling.ReadCalibrations(ctx, s.Quota.DB)
	if err != nil {
		return nil, err
	}
	items := make([]QuotaCalibration, len(list))
	for i, c := range list {
		if items[i], err = json.Marshal(c); err != nil {
			return nil, err
		}
	}
	return AdminListQuotaCalibrations200JSONResponse{Items: items}, nil
}

// AdminStartQuotaCalibration implements POST /admin/quota/calibrations.
func (s *Server) AdminStartQuotaCalibration(ctx context.Context, req AdminStartQuotaCalibrationRequestObject) (AdminStartQuotaCalibrationResponseObject, error) {
	if req.Body == nil || req.Body.ItemId == "" {
		return nil, badRequest("item_id and account_id are required")
	}
	if _, err := s.Store.Q.GetAccount(ctx, req.Body.AccountId); err != nil {
		return nil, mapDomainErr(err)
	}
	c, err := s.Quota.StartCalibration(ctx, req.Body.ItemId, req.Body.AccountId)
	if err != nil {
		return nil, quotaErr(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	s.audit(ctx, "quota.calibration.start", "quota_calibration", jsonID(c.ID), nil, map[string]any{"item_id": req.Body.ItemId,
		"account_id": req.Body.AccountId})
	return AdminStartQuotaCalibration201JSONResponse(raw), nil
}

func jsonID(id int64) string {
	raw, _ := json.Marshal(id)
	return string(raw)
}

// AdminStopQuotaCalibration implements POST /admin/quota/calibrations/{calibrationId}/stop.
func (s *Server) AdminStopQuotaCalibration(ctx context.Context, req AdminStopQuotaCalibrationRequestObject) (AdminStopQuotaCalibrationResponseObject, error) {
	if err := s.Quota.StopCalibration(ctx, req.CalibrationId); err != nil {
		return nil, quotaErr(err)
	}
	s.audit(ctx, "quota.calibration.stop", "quota_calibration", jsonID(req.CalibrationId), nil, nil)
	return AdminStopQuotaCalibration204Response{}, nil
}

// AdminDeleteQuotaCalibration implements DELETE /admin/quota/calibrations/{calibrationId}.
func (s *Server) AdminDeleteQuotaCalibration(ctx context.Context, req AdminDeleteQuotaCalibrationRequestObject) (AdminDeleteQuotaCalibrationResponseObject, error) {
	if err := s.Quota.DeleteCalibration(ctx, req.CalibrationId); err != nil {
		return nil, quotaErr(err)
	}
	s.audit(ctx, "quota.calibration.delete", "quota_calibration", jsonID(req.CalibrationId), nil, nil)
	return AdminDeleteQuotaCalibration204Response{}, nil
}
