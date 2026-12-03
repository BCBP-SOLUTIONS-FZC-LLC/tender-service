package http

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func (h *TenderHandlers) stageRoutes() []Route {
	base := "/tenders/:tender_id/workflows"
	return []Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.listStages}},
		{Method: http.MethodGet, Path: base + "/:stage_id", Phase: 1, Handlers: []gin.HandlerFunc{h.getStage}},
		{Method: http.MethodPost, Path: base + "/:stage_id/cancel", Phase: 1, Handlers: []gin.HandlerFunc{h.cancelStage}},
	}
}

func (h *TenderHandlers) listStages(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	limit, live := 50, false
	var bad []*errcode.FieldError
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 100"})
		}
		limit = n
	}
	if raw := c.Query("live"); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			bad = append(bad, &errcode.FieldError{Field: "live", Message: "is not a boolean"})
		}
		live = b
	}
	if err := Fields(bad...); err != nil {
		AbortWithError(c, err)
		return
	}
	var after *lifecycle.StageCursor
	if raw := c.Query("cursor"); raw != "" {
		at, id, ok := decodeCursor(raw)
		if !ok {
			AbortWithError(c, errcode.New(errcode.InvalidCursor, ""))
			return
		}
		after = &lifecycle.StageCursor{CreatedAt: at, ID: id}
	}
	page, err := h.Tenders.Stages(c.Request.Context(), caller(c), tid, live, after, limit)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, s := range page.Items {
		items[i] = stageJSON(s)
	}
	var next *string
	if page.Next != nil {
		s := encodeCursor(page.Next.CreatedAt, page.Next.ID)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *TenderHandlers) getStage(c *gin.Context) {
	tid, sid, ok := stagePath(c)
	if !ok {
		return
	}
	s, err := h.Tenders.Stage(c.Request.Context(), caller(c), tid, sid)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, stageJSON(s))
}

func (h *TenderHandlers) cancelStage(c *gin.Context) {
	tid, sid, ok := stagePath(c)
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
		Reason *string `json:"reason"`
	}
	if err := DecodeJSON(body, &req); err != nil {
		AbortWithError(c, err)
		return
	}
	if err := Fields(required("reason", req.Reason, 2000)); err != nil {
		AbortWithError(c, err)
		return
	}
	s, _, err := h.Tenders.CancelStage(c.Request.Context(), caller(c), &write.Key{Value: key.Value, Fingerprint: key.Fingerprint},
		tid, sid, *req.Reason)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, stageJSON(s))
}

func stagePath(c *gin.Context) (uuid.UUID, uuid.UUID, bool) {
	tid, ok := tenderID(c)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	sid, err := uuid.Parse(c.Param("stage_id"))
	if err != nil {
		AbortWithError(c, errcode.New(errcode.StageNotFound, ""))
		return uuid.Nil, uuid.Nil, false
	}
	return tid, sid, true
}

func stageJSON(s lifecycle.Stage) gin.H {
	ts := func(t *time.Time) *string {
		if t == nil {
			return nil
		}
		v := t.UTC().Format(time.RFC3339Nano)
		return &v
	}
	return gin.H{
		"id": s.ID, "stage_type": s.Type, "state": s.State, "package_id": s.PackageID, "workflow_id": s.WorkflowID,
		"workflow_version_id": s.WorkflowVersionID, "workflow_instance_id": s.InstanceID, "engine_wanted": s.Wanted,
		"engine_applied": s.Applied, "engine_ended_at": ts(s.EngineEndedAt), "engine_attempts": s.EngineAttempts,
		"started_by_subject_id": s.StartedBySubjectID, "started_at": ts(s.StartedAt), "ended_at": ts(s.EndedAt),
		"created_at": s.CreatedAt.UTC().Format(time.RFC3339Nano), "record_version": s.RecordVersion,
	}
}
