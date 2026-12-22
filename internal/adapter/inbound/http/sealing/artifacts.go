package sealing

import (
	"io"
	"mime"
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

type artifactHandlers struct {
	svc *svcseal.ArtifactService
}

func (h *artifactHandlers) routes() []web.Route {
	deliverable := "/tenders/:tender_id/deliverables/:deliverable_id"
	return []web.Route{
		{Method: http.MethodGet, Path: deliverable + "/artifacts", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: deliverable + "/artifacts", Phase: 1, Sealing: true, Handlers: []gin.HandlerFunc{h.render}},
		{Method: http.MethodPost, Path: deliverable + "/approval", Phase: 1, FreshAuth: true, Sealing: true, Handlers: []gin.HandlerFunc{h.approve}},
		{Method: http.MethodGet, Path: deliverable + "/approval-checks", Phase: 1, Handlers: []gin.HandlerFunc{h.checks}},
		{Method: http.MethodGet, Path: "/tenders/:tender_id/artifacts/:artifact_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodGet, Path: "/tenders/:tender_id/artifacts/:artifact_id/content", Phase: 1, Handlers: []gin.HandlerFunc{h.content}},
	}
}

var artifactStates = map[string]bool{"rendered": true, "sealed": true, "voided": true, "unattached": true}

func (h *artifactHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	var state *sealing.ArtifactState
	if s := c.Query("state"); s != "" {
		if !artifactStates[s] {
			bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not an artifact state"})
		}
		st := sealing.ArtifactState(s)
		state = &st
	}
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var cursor *uuid.UUID
	if after != nil {
		cursor = &after.ID
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], ids[1], state, cursor, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, a := range page {
		items[i] = artifactJSON(ids[0], a)
	}
	next := nextCursor(more, func() string {
		last := page[len(page)-1]
		return web.EncodeCursor(last.CreatedAt, last.ID)
	})
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *artifactHandlers) render(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	body, err := web.ReadOptionalBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	a, _, err := h.svc.Render(c.Request.Context(), web.Caller(c), key, ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, artifactJSON(ids[0], a))
}

func (h *artifactHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "artifact_id")
	if !ok {
		return
	}
	a, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, artifactJSON(ids[0], a))
}

func (h *artifactHandlers) content(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "artifact_id")
	if !ok {
		return
	}
	out, err := h.svc.Content(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = out.Body.Close() }()
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": out.Name}))
	c.Header("Content-Type", out.MediaType)
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, out.Body)
}

var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (h *artifactHandlers) approve(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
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
	var req struct {
		ArtifactID   *uuid.UUID `json:"artifact_id"`
		RenderedHash *string    `json:"rendered_hash"`
		Outcome      *string    `json:"outcome"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.ArtifactID == nil {
		bad = append(bad, &errcode.FieldError{Field: "artifact_id", Message: "is required"})
	}
	if req.RenderedHash == nil || !hashPattern.MatchString(*req.RenderedHash) {
		bad = append(bad, &errcode.FieldError{Field: "rendered_hash", Message: "is required, 64 lower-case hex digits"})
	}
	bad = append(bad, web.Optional("outcome", req.Outcome, 32))
	if req.Outcome != nil && *req.Outcome != "approved" {
		bad = append(bad, &errcode.FieldError{Field: "outcome", Message: "is approved when given"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	in := svcseal.ApproveInput{ArtifactID: *req.ArtifactID, RenderedHash: *req.RenderedHash}
	if req.Outcome != nil {
		in.Outcome = *req.Outcome
	}
	got, _, err := h.svc.Approve(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], in)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, approvalJSON(got))
}

func approvalJSON(got svcseal.Approved) gin.H {
	a := got.Artifact
	out := gin.H{
		"artifact_id": a.ID, "state": a.State, "sealed_hash": a.SealedHash, "sealed_at": web.Time(a.SealedAt), "auth_time": web.Time(a.AuthTime),
		"checks": checksJSON(got.Checks),
	}
	if a.TwoPersonRuleOffReason != nil {
		out["two_person_rule_off_reason"] = *a.TwoPersonRuleOffReason
	}
	return out
}

func (h *artifactHandlers) checks(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	got, err := h.svc.Checks(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, checksJSON(got))
}

func checksJSON(c svcseal.Checks) gin.H {
	returnables := make([]gin.H, len(c.OutstandingReturnables))
	for i, r := range c.OutstandingReturnables {
		returnables[i] = gin.H{"key": r.Key, "name": r.Name, "mark": r.Mark}
	}
	stale := make([]gin.H, len(c.StalePricing))
	for i, p := range c.StalePricing {
		stale[i] = gin.H{"package_id": p.PackageID}
		for field, v := range map[string]*string{
			"price_sent": p.PriceSent, "currency_sent": p.CurrencySent, "price_selected": p.PriceSelected, "currency_selected": p.CurrencySelected,
		} {
			if v != nil {
				stale[i][field] = *v
			}
		}
	}
	return gin.H{
		"is_compiled_offer": c.IsCompiledOffer, "artifact_id": c.ArtifactID, "rendered_hash": c.RenderedHash,
		"price_decision_required": c.PriceDecisionRequired, "price_decision_id": c.PriceDecisionID,
		"price_decision_resting_on_superseded_prices": c.PriceRestingOnSuperseded, "outstanding_returnables": returnables,
		"stale_pricing": stale, "expired_citations": c.ExpiredCitations,
	}
}

// contentPath is the artifact's content route, which download_url names (§7.4.11 step 2).
func contentPath(tenderID, artifactID uuid.UUID) string {
	return web.UserPrefix + "/tenders/" + tenderID.String() + "/artifacts/" + artifactID.String() + "/content"
}

func artifactJSON(tenderID uuid.UUID, a sealing.Artifact) gin.H {
	out := gin.H{
		"id": a.ID, "deliverable_id": a.DeliverableID, "state": a.State, "rendering_template": a.RenderingTemplate,
		"rendered_hash": a.RenderedHash, "sealed_hash": a.SealedHash, "embedded_file_hash": a.EmbeddedFileHash,
		"approver_user_id": a.ApproverID, "approver_department_id": a.ApproverDepartmentID, "signature_image_hash": a.SignatureImageHash,
		"auth_time": web.Time(a.AuthTime), "sealing_key_version": a.SealingKeyVersion, "sealed_at": web.Time(a.SealedAt),
		"source_versions": nonNil(a.SourceVersions), "download_url": nil, "download_expires_at": nil,
		"created_at": a.CreatedAt.UTC().Format(time.RFC3339Nano), "record_version": a.RecordVersion,
	}
	if a.Live() {
		out["download_url"] = contentPath(tenderID, a.ID)
	}
	if a.TwoPersonRuleOffReason != nil {
		out["two_person_rule_off_reason"] = *a.TwoPersonRuleOffReason
	}
	return out
}

func nonNil(ids []uuid.UUID) []uuid.UUID {
	if ids == nil {
		return []uuid.UUID{}
	}
	return ids
}
