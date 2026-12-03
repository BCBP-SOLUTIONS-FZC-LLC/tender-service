package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type FailureHandlers struct {
	Failures *svclc.Failures
}

func (h *FailureHandlers) routes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: "/terminal-failures", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodGet, Path: "/terminal-failures/:failure_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPost, Path: "/terminal-failures/:failure_id/replay", Phase: 1, Handlers: []gin.HandlerFunc{h.replay}},
		{Method: http.MethodPost, Path: "/terminal-failures/:failure_id/dismiss", Phase: 1, Handlers: []gin.HandlerFunc{h.dismiss}},
	}
}

func (h *FailureHandlers) list(c *gin.Context) {
	f := lifecycle.FailureFilter{Limit: 50}
	var bad []*errcode.FieldError
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 100"})
		}
		f.Limit = n
	}
	switch c.DefaultQuery("state", "open") {
	case "open":
	case "all":
		f.IncludeResolved = true
	default:
		bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not open or all"})
	}
	f.TenderID = queryUUID(c, "tender_id", &bad)
	if op, ok := c.GetQuery("operation"); ok {
		if fe := CheckText("operation", op, 64); fe != nil {
			bad = append(bad, fe)
		}
		f.Operation = &op
	}
	if err := Fields(bad...); err != nil {
		AbortWithError(c, err)
		return
	}
	if raw := c.Query("cursor"); raw != "" {
		at, id, ok := decodeCursor(raw)
		if !ok {
			AbortWithError(c, errcode.New(errcode.InvalidCursor, ""))
			return
		}
		f.After = &lifecycle.StageCursor{CreatedAt: at, ID: id}
	}
	page, err := h.Failures.List(c.Request.Context(), caller(c), f)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, r := range page.Items {
		items[i] = failureJSON(svclc.FailureDetail{Failure: r})
	}
	var next *string
	if page.Next != nil {
		s := encodeCursor(page.Next.CreatedAt, page.Next.ID)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *FailureHandlers) get(c *gin.Context) {
	fid, ok := failureID(c)
	if !ok {
		return
	}
	d, err := h.Failures.Get(c.Request.Context(), caller(c), fid)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, failureJSON(d))
}

func (h *FailureHandlers) replay(c *gin.Context) { h.resolve(c, h.Failures.Replay) }

func (h *FailureHandlers) dismiss(c *gin.Context) { h.resolve(c, h.Failures.Dismiss) }

type resolveFn func(ctx context.Context, id identity.Identity, key *write.Key, failureID uuid.UUID, note *string) (svclc.FailureDetail, bool, error)

func (h *FailureHandlers) resolve(c *gin.Context, fn resolveFn) {
	fid, ok := failureID(c)
	if !ok {
		return
	}
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	key, err := IdempotencyKey(c, body)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	var req struct {
		Note *string `json:"note"`
	}
	if err := DecodeJSON(body, &req); err != nil {
		AbortWithError(c, err)
		return
	}
	if err := Fields(optional("note", req.Note, 2000)); err != nil {
		AbortWithError(c, err)
		return
	}
	d, _, err := fn(c.Request.Context(), caller(c), &write.Key{Value: key.Value, Fingerprint: key.Fingerprint}, fid, req.Note)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, failureJSON(d))
}

func failureID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("failure_id"))
	if err != nil {
		AbortWithError(c, errcode.New(errcode.TerminalFailureNotFound, ""))
		return uuid.Nil, false
	}
	return id, true
}

func failureJSON(d svclc.FailureDetail) gin.H {
	ts := func(t *time.Time) *string {
		if t == nil {
			return nil
		}
		v := t.UTC().Format(time.RFC3339Nano)
		return &v
	}
	out := gin.H{
		"id": d.ID, "tender_id": d.TenderID, "operation": d.Operation, "subject_id": d.SubjectID, "attempts": d.Attempts,
		"error_code": d.ErrorCode, "last_attempt_at": d.LastAttemptAt.UTC().Format(time.RFC3339Nano),
		"resolved_at": ts(d.ResolvedAt), "resolution": d.Resolution, "resolved_by_subject_id": d.ResolvedBySubjectID,
		"created_at": d.CreatedAt.UTC().Format(time.RFC3339Nano), "record_version": d.RecordVersion,
	}
	if len(d.Inputs) > 0 {
		out["inputs"] = json.RawMessage(d.Inputs)
	}
	if d.PeerMessage != nil {
		out["peer_message"] = *d.PeerMessage
	}
	return out
}
