package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type failureHandlers struct {
	Failures *svclc.Failures
}

func (h *failureHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/terminal-failures", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodGet, Path: "/terminal-failures/:failure_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPost, Path: "/terminal-failures/:failure_id/replay", Phase: 1, Handlers: []gin.HandlerFunc{h.replay}},
		{Method: http.MethodPost, Path: "/terminal-failures/:failure_id/dismiss", Phase: 1, Handlers: []gin.HandlerFunc{h.dismiss}},
	}
}

func (h *failureHandlers) list(c *gin.Context) {
	var bad []*errcode.FieldError
	f := lifecycle.FailureFilter{Limit: web.ParseLimit(c, &bad)}
	switch c.DefaultQuery("state", "open") {
	case "open":
	case "all":
		f.IncludeResolved = true
	default:
		bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not open or all"})
	}
	f.TenderID = web.QueryUUID(c, "tender_id", &bad)
	if op, ok := c.GetQuery("operation"); ok {
		if fe := web.CheckText("operation", op, 64); fe != nil {
			bad = append(bad, fe)
		}
		f.Operation = &op
	}
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	f.After = cursor(after)
	page, err := h.Failures.List(c.Request.Context(), web.Caller(c), f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, r := range page.Items {
		items[i] = failureJSON(svclc.FailureDetail{Failure: r})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": nextCursor(page.Next)})
}

func (h *failureHandlers) get(c *gin.Context) {
	fid, ok := failureID(c)
	if !ok {
		return
	}
	d, err := h.Failures.Get(c.Request.Context(), web.Caller(c), fid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, failureJSON(d))
}

func (h *failureHandlers) replay(c *gin.Context) { h.resolve(c, h.Failures.Replay) }

func (h *failureHandlers) dismiss(c *gin.Context) { h.resolve(c, h.Failures.Dismiss) }

type resolveFn func(ctx context.Context, id identity.Identity, key *write.Key, failureID uuid.UUID, note *string) (svclc.FailureDetail, bool, error)

func (h *failureHandlers) resolve(c *gin.Context, fn resolveFn) {
	fid, ok := failureID(c)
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
		Note *string `json:"note"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.Optional("note", req.Note, 2000)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, _, err := fn(c.Request.Context(), web.Caller(c), key, fid, req.Note)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, failureJSON(d))
}

func failureID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("failure_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.TerminalFailureNotFound, ""))
		return uuid.Nil, false
	}
	return id, true
}

// withoutSealedComments leaves the review comments of an unapplied step out of its record's inputs, which an operator
// reads. They are the replay payload of the authoring runs job (LLD §7.3.26 item 8).
func withoutSealedComments(inputs []byte) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(inputs, &fields) != nil {
		return inputs
	}
	delete(fields, lifecycle.InputSealedComments)
	out, err := json.Marshal(fields)
	if err != nil {
		return inputs
	}
	return out
}

func failureJSON(d svclc.FailureDetail) gin.H {
	out := gin.H{
		"id": d.ID, "tender_id": d.TenderID, "operation": d.Operation, "subject_id": d.SubjectID, "attempts": d.Attempts,
		"error_code": d.ErrorCode, "last_attempt_at": d.LastAttemptAt.UTC().Format(time.RFC3339Nano),
		"resolved_at": web.Time(d.ResolvedAt), "resolution": d.Resolution, "resolved_by_subject_id": d.ResolvedBySubjectID,
		"created_at": d.CreatedAt.UTC().Format(time.RFC3339Nano), "record_version": d.RecordVersion,
	}
	if len(d.Inputs) > 0 {
		out["inputs"] = withoutSealedComments(d.Inputs)
	}
	if d.PeerMessage != nil {
		out["peer_message"] = *d.PeerMessage
	}
	return out
}
