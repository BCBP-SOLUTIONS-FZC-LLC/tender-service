package commercial

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type settingsHandlers struct {
	svc *svccomm.Settings
}

func (h *settingsHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenant-settings", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: "/tenant-settings", Phase: 1, Handlers: []gin.HandlerFunc{h.update}},
		{Method: http.MethodGet, Path: "/approval-limits", Phase: 1, Handlers: []gin.HandlerFunc{h.limits}},
		{Method: http.MethodPut, Path: "/approval-limits", Phase: 1, Handlers: []gin.HandlerFunc{h.putLimits}},
		{Method: http.MethodGet, Path: "/exchange-rates", Phase: 1, Handlers: []gin.HandlerFunc{h.rates}},
		{Method: http.MethodPut, Path: "/exchange-rates", Phase: 1, Handlers: []gin.HandlerFunc{h.putRates}},
		{Method: http.MethodGet, Path: "/company-positions", Phase: 1, Handlers: []gin.HandlerFunc{h.positions}},
		{Method: http.MethodPut, Path: "/company-positions", Phase: 1, Handlers: []gin.HandlerFunc{h.putPositions}},
	}
}

func (h *settingsHandlers) get(c *gin.Context) {
	s, err := h.svc.Get(c.Request.Context(), web.Caller(c))
	respond(c, s, err, settingsJSON)
}

type updateSettingsBody struct {
	RecordVersion *int64 `json:"record_version"`
	commercial.SettingsPatch
}

func (h *settingsHandlers) update(c *gin.Context) {
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req updateSettingsBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		web.AbortWithError(c, web.Validation("record_version", "is required"))
		return
	}
	s, err := h.svc.Update(c.Request.Context(), web.Caller(c), *req.RecordVersion, req.SettingsPatch)
	respond(c, s, err, settingsJSON)
}

func (h *settingsHandlers) limits(c *gin.Context) {
	s, check, err := h.svc.Limits(c.Request.Context(), web.Caller(c))
	respond(c, s, err, limitsJSON(check))
}

type limitBody struct {
	DecisionKind         *string    `json:"decision_kind"`
	MinValue             *string    `json:"min_value"`
	MinRiskScore         *float64   `json:"min_risk_score"`
	ApproverRole         *string    `json:"approver_role"`
	ApproverDepartmentID *uuid.UUID `json:"approver_department_id"`
	ApproverRoleLevel    *string    `json:"approver_role_level"`
}

func (h *settingsHandlers) putLimits(c *gin.Context) {
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		RecordVersion *int64       `json:"record_version"`
		Limits        *[]limitBody `json:"limits"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	var limits []commercial.ApprovalLimit
	if req.Limits == nil {
		bad = append(bad, &errcode.FieldError{Field: "limits", Message: "is required"})
	} else {
		for i, l := range *req.Limits {
			if l.DecisionKind == nil {
				bad = append(bad, &errcode.FieldError{Field: commercial.FieldAt("limits", i, "decision_kind"), Message: "is required"})
				continue
			}
			limits = append(limits, commercial.ApprovalLimit{DecisionKind: commercial.DecisionKind(*l.DecisionKind), MinValue: l.MinValue,
				MinRiskScore: l.MinRiskScore, ApproverRole: l.ApproverRole, ApproverDepartmentID: l.ApproverDepartmentID,
				ApproverRoleLevel: l.ApproverRoleLevel})
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, err := h.svc.PutLimits(c.Request.Context(), web.Caller(c), *req.RecordVersion, limits)
	// The write refuses a role that does not qualify, so its answer is checked and holds no warning (§5.2.6.7.4).
	respond(c, s, err, limitsJSON(commercial.RoleCheck{Checked: true}))
}

func (h *settingsHandlers) rates(c *gin.Context) {
	s, err := h.svc.Rates(c.Request.Context(), web.Caller(c))
	respond(c, s, err, ratesJSON)
}

func (h *settingsHandlers) putRates(c *gin.Context) {
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		RecordVersion *int64                     `json:"record_version"`
		Rates         *[]commercial.ExchangeRate `json:"rates"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if req.Rates == nil {
		bad = append(bad, &errcode.FieldError{Field: "rates", Message: "is required"})
	} else {
		for i, r := range *req.Rates {
			for _, f := range [][2]string{{"currency", r.Currency}, {"rate", r.Rate}, {"as_of", r.AsOf}, {"source", r.Source}} {
				if f[1] == "" {
					bad = append(bad, &errcode.FieldError{Field: commercial.FieldAt("rates", i, f[0]), Message: "is required"})
				}
			}
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, err := h.svc.PutRates(c.Request.Context(), web.Caller(c), *req.RecordVersion, *req.Rates)
	respond(c, s, err, ratesJSON)
}

func (h *settingsHandlers) positions(c *gin.Context) {
	s, err := h.svc.Positions(c.Request.Context(), web.Caller(c))
	respond(c, s, err, positionsJSON)
}

type positionBody struct {
	FieldKey      *string  `json:"field_key"`
	Direction     *string  `json:"direction"`
	AcceptedBound *float64 `json:"accepted_bound"`
	FallbackBound *float64 `json:"fallback_bound"`
	Unit          *string  `json:"unit"`
}

func (h *settingsHandlers) putPositions(c *gin.Context) {
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		RecordVersion *int64          `json:"record_version"`
		Positions     *[]positionBody `json:"positions"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	var positions []commercial.ContractPosition
	if req.Positions == nil {
		bad = append(bad, &errcode.FieldError{Field: "positions", Message: "is required"})
	} else {
		for i, p := range *req.Positions {
			missing := false
			for _, r := range []struct {
				absent bool
				field  string
			}{{p.FieldKey == nil, "field_key"}, {p.Direction == nil, "direction"}, {p.AcceptedBound == nil, "accepted_bound"}} {
				if r.absent {
					bad = append(bad, &errcode.FieldError{Field: commercial.FieldAt("positions", i, r.field), Message: "is required"})
					missing = true
				}
			}
			if missing {
				continue
			}
			positions = append(positions, commercial.ContractPosition{FieldKey: *p.FieldKey, Direction: *p.Direction, AcceptedBound: *p.AcceptedBound,
				FallbackBound: p.FallbackBound, Unit: p.Unit})
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, err := h.svc.PutPositions(c.Request.Context(), web.Caller(c), *req.RecordVersion, positions)
	respond(c, s, err, positionsJSON)
}

func respond(c *gin.Context, s commercial.Settings, err error, render func(commercial.Settings) gin.H) {
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, render(s))
}

func settingsJSON(s commercial.Settings) gin.H {
	out := gin.H{
		"two_person_rule": s.TwoPersonRule, "handover_hold_days": s.HandoverHoldDays,
		"deleted_document_retention_days": s.DeletedDocumentRetentionDays, "record_retention_years": s.RecordRetentionYears,
		"won_review_days": s.WonReviewDays, "deadline_warning_days": s.DeadlineWarningDays, "base_currency": s.BaseCurrency,
		"single_senior_approver": s.SingleSeniorApprover, "returnables_hard_stop": s.ReturnablesHardStop,
		"approval_limits": commercial.OrEmpty(s.ApprovalLimits), "contract_positions": commercial.OrEmpty(s.ContractPositions),
		"bid_cost_categories": commercial.OrEmpty(s.BidCostCategories),
		"record_version":      s.RecordVersion, "updated_at": web.Time(&s.UpdatedAt),
	}
	if s.TwoPersonRuleOffReason != nil {
		out[commercial.FieldTwoPersonRuleOffReason] = *s.TwoPersonRuleOffReason
	}
	return out
}

func limitsJSON(check commercial.RoleCheck) func(commercial.Settings) gin.H {
	return func(s commercial.Settings) gin.H {
		return gin.H{"limits": commercial.OrEmpty(s.ApprovalLimits), "record_version": s.RecordVersion,
			"roles_checked": check.Checked, "role_warnings": commercial.OrEmpty(check.Warnings)}
	}
}

func ratesJSON(s commercial.Settings) gin.H {
	return gin.H{"base_currency": s.BaseCurrency, "rates": commercial.OrEmpty(s.ExchangeRates), "record_version": s.RecordVersion}
}

func positionsJSON(s commercial.Settings) gin.H {
	return gin.H{"positions": commercial.OrEmpty(s.ContractPositions), "record_version": s.RecordVersion}
}
