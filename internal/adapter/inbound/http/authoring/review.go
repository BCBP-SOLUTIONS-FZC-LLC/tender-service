package authoring

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type reviewHandlers struct {
	svc *svcauth.Authoring
}

func (h *reviewHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodPost, Path: "/tenders/:tender_id/deliverables/:deliverable_id/review-submission", Phase: 1,
			Handlers: []gin.HandlerFunc{h.submit}},
		{Method: http.MethodPost, Path: "/tenders/:tender_id/sections/:section_id/reviews", Phase: 1, Handlers: []gin.HandlerFunc{h.outcome}},
	}
}

// keyed reads the path ids, the body and its Idempotency-Key.
func keyed(c *gin.Context, names ...string) ([]uuid.UUID, []byte, *write.Key, bool) {
	ids, ok := pathIDs(c, names...)
	if !ok {
		return nil, nil, nil, false
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return nil, nil, nil, false
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return nil, nil, nil, false
	}
	return ids, body, key, true
}

func (h *reviewHandlers) submit(c *gin.Context) {
	ids, body, k, ok := keyed(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	var req struct {
		RecordVersion *int64 `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		web.AbortWithError(c, web.Validation("record_version", "is required"))
		return
	}
	m, _, err := h.svc.SubmitForReview(c.Request.Context(), web.Caller(c), k, ids[0], ids[1], *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, movedJSON(m))
}

func movedJSON(m svcauth.Moved) gin.H {
	out := deliverableJSON(svcauth.DeliverableView{Deliverable: m.Deliverable})
	delete(out, "section_counts")
	out["artifact_id"] = m.ArtifactID
	out["artifact_voided"] = m.ArtifactVoided
	return out
}

type commentJSON struct {
	Body     *string         `json:"body"`
	Quote    *string         `json:"quoted_passage"`
	Position json.RawMessage `json:"passage_position"`
}

func comments(field string, in []commentJSON, bad *[]*errcode.FieldError) []svcauth.CommentInput {
	out := make([]svcauth.CommentInput, 0, len(in))
	if field != "" {
		field += "."
	}
	for _, c := range in {
		if fe := web.Required(field+"body", c.Body, 20000); fe != nil {
			*bad = append(*bad, fe)
			continue
		}
		if fe := web.Optional(field+"quoted_passage", c.Quote, 2000); fe != nil {
			*bad = append(*bad, fe)
		}
		out = append(out, svcauth.CommentInput{Body: *c.Body, Quote: c.Quote, Position: c.Position})
	}
	return out
}

func (h *reviewHandlers) outcome(c *gin.Context) {
	ids, body, k, ok := keyed(c, "tender_id", "section_id")
	if !ok {
		return
	}
	var req struct {
		Tier                 *int          `json:"tier"`
		Outcome              *string       `json:"outcome"`
		ContentVersionID     *uuid.UUID    `json:"content_version_id"`
		SectionRecordVersion *int64        `json:"section_record_version"`
		Comments             []commentJSON `json:"comments"`
		AdditionalReturns    []struct {
			SectionID        *uuid.UUID    `json:"section_id"`
			ContentVersionID *uuid.UUID    `json:"content_version_id"`
			Comments         []commentJSON `json:"comments"`
		} `json:"additional_returns"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.Tier == nil || (*req.Tier != 2 && *req.Tier != 3) {
		bad = append(bad, &errcode.FieldError{Field: "tier", Message: "is 2 or 3"})
	}
	if req.Outcome == nil || (*req.Outcome != "approve" && *req.Outcome != "return") {
		bad = append(bad, &errcode.FieldError{Field: "outcome", Message: "is approve or return"})
	}
	if req.ContentVersionID == nil {
		bad = append(bad, &errcode.FieldError{Field: "content_version_id", Message: "is required"})
	}
	if req.SectionRecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "section_record_version", Message: "is required"})
	}
	in := svcauth.OutcomeInput{Comments: comments("comments", req.Comments, &bad)}
	for _, r := range req.AdditionalReturns {
		if r.SectionID == nil || r.ContentVersionID == nil {
			bad = append(bad, &errcode.FieldError{Field: "additional_returns", Message: "names a section_id and a content_version_id"})
			continue
		}
		in.AdditionalReturns = append(in.AdditionalReturns, svcauth.ReturnedSection{
			SectionID: *r.SectionID, ContentVersionID: *r.ContentVersionID, Comments: comments("additional_returns.comments", r.Comments, &bad),
		})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	in.Tier, in.Approve = authoring.Tier(*req.Tier), *req.Outcome == "approve"
	in.ContentVersionID, in.SectionRecordVersion = *req.ContentVersionID, *req.SectionRecordVersion
	res, _, err := h.svc.RecordOutcome(c.Request.Context(), web.Caller(c), k, ids[0], ids[1], in)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	outcomes := make([]gin.H, len(res.Outcomes))
	for i, o := range res.Outcomes {
		outcomes[i] = OutcomeJSON(o)
	}
	sections := make([]gin.H, len(res.Sections))
	for i, s := range res.Sections {
		sections[i] = gin.H{"id": s.ID, "state": s.State, "tier_reached": s.TierReached}
	}
	c.JSON(http.StatusOK, gin.H{
		"outcomes": outcomes, "sections": sections, "deliverable_state": res.DeliverableState, "step_action": res.StepAction,
		"artifact_id": res.ArtifactID,
	})
}
