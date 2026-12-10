package sealing

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

type riskHandlers struct {
	svc *svcseal.Risk
}

func (h *riskHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/risk-profile"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodGet, Path: base + "/versions", Phase: 1, Handlers: []gin.HandlerFunc{h.versions}},
		{Method: http.MethodPost, Path: base + "/recompute", Phase: 1, Handlers: []gin.HandlerFunc{h.recompute}},
	}
}

func (h *riskHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var version *int
	if raw := c.Query("version"); raw != "" {
		n64, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || n64 < 1 {
			web.AbortWithError(c, web.Validation("version", "is not a version number up to 2147483647"))
			return
		}
		n := int(n64)
		version = &n
	}
	p, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], version)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, riskJSON(p))
}

func (h *riskHandlers) versions(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	before, err := web.DecodeOffset(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var cursor *int
	if before > 0 {
		cursor = &before
	}
	page, more, err := h.svc.Versions(c.Request.Context(), web.Caller(c), ids[0], cursor, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, v := range page {
		items[i] = gin.H{"id": v.ID, "version_no": v.VersionNo, "kti_version_id": v.KTIVersionID, "rule_version": v.RuleVersion,
			"score": scoreValue(v.Score), "recommend_bid": v.RecommendBid, "created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano)}
	}
	next := nextCursor(more, func() string { return web.EncodeOffset(page[len(page)-1].VersionNo) })
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *riskHandlers) recompute(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	body, err := web.ReadOptionalBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	k, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	res, _, err := h.svc.RecomputeByUser(c.Request.Context(), web.Caller(c), k, ids[0])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"recomputed": res.Recomputed, "risk_profile": riskJSON(res.Profile)})
}

// riskLabel names what the score covers in the first release: contract terms only (business Decision 18).
const riskLabel = "Contract risk"

func riskJSON(p sealing.RiskProfile) gin.H {
	factors := p.Factors
	if factors == nil {
		factors = []sealing.RiskFactor{}
	}
	return gin.H{
		"label": riskLabel,
		"id":    p.ID, "tender_id": p.TenderID, "version_no": p.VersionNo, "kti_version_id": p.KTIVersionID, "rule_version": p.RuleVersion,
		"score": scoreValue(p.Score), "factors": factors, "recommend_bid": p.RecommendBid, "inputs": p.Inputs,
		"created_at": p.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// scoreValue is a stored score as the number the contract names.
func scoreValue(score string) float64 {
	f, _ := strconv.ParseFloat(score, 64)
	return f
}
