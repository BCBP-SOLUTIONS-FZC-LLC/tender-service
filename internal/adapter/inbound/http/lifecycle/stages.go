package lifecycle

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func (h *tenderHandlers) stageRoutes() []web.Route {
	base := "/tenders/:tender_id/workflows"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.listStages}},
		{Method: http.MethodPost, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.assignWorkflow}},
		{Method: http.MethodGet, Path: base + "/:stage_id", Phase: 1, Handlers: []gin.HandlerFunc{h.getStage}},
		{Method: http.MethodPost, Path: base + "/:stage_id/cancel", Phase: 1, Handlers: []gin.HandlerFunc{h.cancelStage}},
	}
}

func (h *tenderHandlers) listStages(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit, live := web.ParseLimit(c, &bad), false
	if raw := c.Query("live"); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			bad = append(bad, &errcode.FieldError{Field: "live", Message: "is not a boolean"})
		}
		live = b
	}
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	page, err := h.Tenders.Stages(c.Request.Context(), web.Caller(c), tid, live, cursor(after), limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, s := range page.Items {
		items[i] = stageJSON(s)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": nextCursor(page.Next)})
}

func (h *tenderHandlers) getStage(c *gin.Context) {
	tid, sid, ok := stagePath(c)
	if !ok {
		return
	}
	s, err := h.Tenders.Stage(c.Request.Context(), web.Caller(c), tid, sid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, stageJSON(s))
}

func (h *tenderHandlers) cancelStage(c *gin.Context) {
	tid, sid, ok := stagePath(c)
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
		Reason *string `json:"reason"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.RequiredNonBlank("reason", req.Reason, 2000)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, _, err := h.Tenders.CancelStage(c.Request.Context(), web.Caller(c), key,
		tid, sid, *req.Reason)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, stageJSON(s))
}

// splitOverrides parses the values of assignee_overrides and returns the node keys whose value is no UUID, sorted.
func splitOverrides(raw map[string]string) (map[string]uuid.UUID, []string) {
	good := make(map[string]uuid.UUID, len(raw))
	var bad []string
	for k, v := range raw {
		id, err := uuid.Parse(v)
		if err != nil {
			bad = append(bad, k)
			continue
		}
		good[k] = id
	}
	slices.Sort(bad)
	return good, bad
}

func (h *tenderHandlers) assignWorkflow(c *gin.Context) {
	tid, ok := tenderID(c)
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
		WorkflowID        *uuid.UUID        `json:"workflow_id"`
		AssigneeOverrides map[string]string `json:"assignee_overrides"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.WorkflowID == nil {
		web.AbortWithError(c, web.Fields(&errcode.FieldError{Field: "workflow_id", Message: "is required"}))
		return
	}
	overrides, invalid := splitOverrides(req.AssigneeOverrides)
	got, _, err := h.Assignment.Assign(c.Request.Context(), web.Caller(c), key, tid,
		svclc.AssignInput{WorkflowID: *req.WorkflowID, AssigneeOverrides: overrides, InvalidOverrides: invalid})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	status, start := http.StatusAccepted, "pending"
	if got.Accepted {
		status, start = http.StatusCreated, "accepted"
	}
	c.JSON(status, gin.H{"stage": stageJSON(got.Stage), "engine_start": start})
}

func stagePath(c *gin.Context) (uuid.UUID, uuid.UUID, bool) {
	tid, ok := tenderID(c)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	sid, err := uuid.Parse(c.Param("stage_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.StageNotFound, ""))
		return uuid.Nil, uuid.Nil, false
	}
	return tid, sid, true
}

func stageJSON(s lifecycle.Stage) gin.H {
	return gin.H{
		"id": s.ID, "stage_type": s.Type, "state": s.State, "package_id": s.PackageID, "workflow_id": s.WorkflowID,
		"workflow_version_id": s.WorkflowVersionID, "workflow_instance_id": s.InstanceID, "engine_wanted": s.Wanted,
		"engine_applied": s.Applied, "engine_ended_at": web.Time(s.EngineEndedAt), "engine_attempts": s.EngineAttempts,
		"started_by_subject_id": s.StartedBySubjectID, "started_at": web.Time(s.StartedAt), "ended_at": web.Time(s.EndedAt),
		"created_at": s.CreatedAt.UTC().Format(time.RFC3339Nano), "record_version": s.RecordVersion,
	}
}
