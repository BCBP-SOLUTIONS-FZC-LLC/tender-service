package authoring

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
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
	} else if *req.SectionRecordVersion < 1 {
		bad = append(bad, &errcode.FieldError{Field: "section_record_version", Message: "is a positive integer"})
	}
	in := svcauth.OutcomeInput{Comments: comments("comments", req.Comments, &bad)}
	returnsOnApprove := req.Outcome != nil && *req.Outcome == "approve" && len(req.AdditionalReturns) > 0
	if returnsOnApprove {
		bad = append(bad, &errcode.FieldError{Field: "additional_returns", Message: "is allowed only with the outcome return"})
	}
	for _, r := range req.AdditionalReturns {
		if returnsOnApprove {
			break
		}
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
