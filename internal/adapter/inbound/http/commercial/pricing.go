package commercial

import (
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type pricingHandlers struct {
	svc *svccomm.Pricing
}

func (h *pricingHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/pricing-handoffs"
	item := base + "/:handoff_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: base + "/status", Phase: 2, Handlers: []gin.HandlerFunc{h.status}},
		{Method: http.MethodGet, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPut, Path: item + "/result", Phase: 2, Handlers: []gin.HandlerFunc{h.result}},
		{Method: http.MethodGet, Path: item + "/content", Phase: 2, Handlers: []gin.HandlerFunc{h.content}},
	}
}

func (h *pricingHandlers) content(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "handoff_id")
	if !ok {
		return
	}
	rec, body, err := h.svc.Content(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = body.Close() }()
	c.Header("Content-Disposition", `attachment; filename="pricing-`+rec.ID.String()+`.zip"`)
	c.Header("Content-Length", strconv.FormatInt(rec.BundleSizeBytes, 10))
	c.Header("Content-Type", "application/zip")
	c.Status(http.StatusOK)
	// A failure after the headers cuts the body short of its declared length.
	_, _ = io.Copy(c.Writer, body)
}

func (h *pricingHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	cur, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var after *portcomm.HandoffCursor
	if cur != nil {
		after = &portcomm.HandoffCursor{SentAt: cur.At, ID: cur.ID}
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, p := range page {
		items[i] = handoffJSON(p)
	}
	var next *string
	if more {
		last := page[len(page)-1]
		s := web.EncodeCursor(last.SentAt, last.ID)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *pricingHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "handoff_id")
	if !ok {
		return
	}
	rec, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := handoffJSON(rec)
	out["bundle_download_url"] = web.UserPrefix + "/tenders/" + ids[0].String() + "/pricing-handoffs/" + ids[1].String() + "/content"
	c.JSON(http.StatusOK, out)
}

func (h *pricingHandlers) status(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	st, err := h.svc.Status(c.Request.Context(), web.Caller(c), ids[0])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(st.Items))
	for i, it := range st.Items {
		items[i] = gin.H{"package_id": it.PackageID}
		setIf(items[i], "price_sent", it.PriceSent)
		setIf(items[i], "currency_sent", it.CurrencySent)
		setIf(items[i], "price_selected", it.PriceSelected)
		setIf(items[i], "currency_selected", it.CurrencySelected)
	}
	out := gin.H{
		"has_handoff": st.HasHandoff, "stale": st.Stale, "items": items,
		"price_decision_resting_on_superseded_prices": st.Superseded,
	}
	setIf(out, "latest_handoff_id", st.LatestHandoffID)
	setIf(out, "latest_price_decision_id", st.DecisionID)
	setIf(out, "latest_price_change_at", web.Time(st.LatestChangeAt))
	c.JSON(http.StatusOK, out)
}

type pricingCreateBody struct {
	BoQ      *uuid.UUID `json:"boq_document_version_id"`
	Estimate *uuid.UUID `json:"resource_estimate_document_version_id"`
}

func (h *pricingHandlers) create(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req pricingCreateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.BoQ == nil {
		web.AbortWithError(c, web.Fields(&errcode.FieldError{Field: "boq_document_version_id", Message: "is required"}))
		return
	}
	rec, _, err := h.svc.Create(c.Request.Context(), web.Caller(c), key, ids[0], svccomm.NewHandoff{BoQVersionID: *req.BoQ, ResourceEstimateVersionID: req.Estimate})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, handoffJSON(rec))
}

type pricingResultBody struct {
	RecordVersion *int64     `json:"record_version"`
	Deliverable   *uuid.UUID `json:"priced_deliverable_id"`
	DirectCost    *string    `json:"direct_cost"`
	IndirectCost  *string    `json:"indirect_cost"`
	RiskCost      *string    `json:"risk_cost"`
	Currency      *string    `json:"currency"`
}

func (b pricingResultBody) check() []*errcode.FieldError {
	var bad []*errcode.FieldError
	if b.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if b.Deliverable == nil {
		bad = append(bad, &errcode.FieldError{Field: "priced_deliverable_id", Message: "is required"})
	}
	for _, m := range []struct {
		field string
		v     *string
	}{{"direct_cost", b.DirectCost}, {"indirect_cost", b.IndirectCost}, {"risk_cost", b.RiskCost}} {
		if m.v == nil || !commercial.NonNegativeMoney(*m.v) {
			bad = append(bad, &errcode.FieldError{Field: m.field, Message: "is not an amount of at least zero with at most two decimals"})
		}
	}
	if b.Currency == nil || !commercial.ValidCurrency(*b.Currency) {
		bad = append(bad, &errcode.FieldError{Field: "currency", Message: "is not an ISO 4217 code"})
	}
	return bad
}

func (h *pricingHandlers) result(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "handoff_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req pricingResultBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(req.check()...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	rec, err := h.svc.Return(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion, commercial.PricedResult{
		DeliverableID: *req.Deliverable, DirectCost: *req.DirectCost, IndirectCost: *req.IndirectCost, RiskCost: *req.RiskCost, Currency: *req.Currency,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, handoffJSON(rec))
}

func handoffJSON(r commercial.Handoff) gin.H {
	prices := make([]gin.H, len(r.VendorPrices))
	for i, p := range r.VendorPrices {
		prices[i] = gin.H{"package_id": p.PackageID}
		setIf(prices[i], "amount", p.Amount)
		setIf(prices[i], "currency", p.Currency)
	}
	out := gin.H{
		"id": r.ID, "tender_id": r.TenderID, "state": r.State(), "sent_at": web.Time(&r.SentAt), "sent_by_user_id": r.SentByID,
		"kti_version_id": r.KTIVersionID, "vendor_prices": prices, "bundle_hash": r.BundleHash, "record_version": r.RecordVersion,
	}
	setIf(out, "returned_at", web.Time(r.ReturnedAt))
	setIf(out, "priced_deliverable_id", r.PricedDeliverableID)
	setIf(out, "direct_cost", r.DirectCost)
	setIf(out, "indirect_cost", r.IndirectCost)
	setIf(out, "risk_cost", r.RiskCost)
	setIf(out, "currency", r.Currency)
	return out
}
