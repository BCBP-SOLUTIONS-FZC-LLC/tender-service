package authoring

import (
	"net/http"

	"github.com/gin-gonic/gin"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

type forceHandlers struct {
	svc *svcauth.Authoring
}

func (h *forceHandlers) routes() []web.Route {
	d := "/tenders/:tender_id/deliverables/:deliverable_id"
	return []web.Route{
		{Method: http.MethodPost, Path: d + "/abandon", Phase: 1, Handlers: []gin.HandlerFunc{h.abandon}},
		{Method: http.MethodPost, Path: d + "/reopen", Phase: 1, Handlers: []gin.HandlerFunc{h.reopen}},
		{Method: http.MethodPost, Path: d + "/force-back", Phase: 1, Handlers: []gin.HandlerFunc{h.forceBack}},
		{Method: http.MethodPut, Path: d + "/profile-version", Phase: 1, Handlers: []gin.HandlerFunc{h.profile}},
	}
}

type reasonRequest struct {
	Reason         *string `json:"reason"`
	RecordVersion  *int64  `json:"record_version"`
	ProfileVersion *string `json:"profile_version"`
}

func readReason(c *gin.Context, body []byte, profile bool) (reasonRequest, bool) {
	var req reasonRequest
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return req, false
	}
	bad := []*errcode.FieldError{web.RequiredNonBlank("reason", req.Reason, 500)}
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if profile {
		bad = append(bad, web.Required("profile_version", req.ProfileVersion, 64))
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return req, false
	}
	return req, true
}

func (h *forceHandlers) abandon(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	req, ok := readReason(c, body, false)
	if !ok {
		return
	}
	f, _, err := h.svc.Abandon(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.Reason, *req.RecordVersion)
	respondForced(c, f, err, false)
}

func (h *forceHandlers) reopen(c *gin.Context)    { h.back(c, true) }
func (h *forceHandlers) forceBack(c *gin.Context) { h.back(c, false) }

func (h *forceHandlers) back(c *gin.Context, reopen bool) {
	ids, body, key, ok := keyed(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	req, ok := readReason(c, body, false)
	if !ok {
		return
	}
	f, _, err := h.svc.ForceBack(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.Reason, *req.RecordVersion, reopen)
	respondForced(c, f, err, false)
}

func (h *forceHandlers) profile(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	req, ok := readReason(c, body, true)
	if !ok {
		return
	}
	f, _, err := h.svc.MoveProfile(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.ProfileVersion, *req.Reason, *req.RecordVersion)
	respondForced(c, f, err, true)
}

func respondForced(c *gin.Context, f svcauth.Forced, err error, profile bool) {
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	moves := make([]gin.H, len(f.Moves))
	for i, m := range f.Moves {
		moves[i] = gin.H{"section_id": m.SectionID, "entry_key": m.EntryKey, "action": m.Action, "from_state": m.From, "to_state": m.To,
			"tier_reached": m.TierReached}
	}
	d := movedJSON(f.Moved)
	if profile {
		c.JSON(http.StatusOK, gin.H{"deliverable": d, "section_moves": moves})
		return
	}
	d["section_moves"] = moves
	c.JSON(http.StatusOK, d)
}
