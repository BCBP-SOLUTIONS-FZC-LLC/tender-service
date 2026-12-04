package lifecycle

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type stepHandlers struct {
	Steps *svclc.Steps
}

func (h *stepHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/workflows/:stage_id/steps"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base + "/:step_id/completion", Phase: 1, Handlers: []gin.HandlerFunc{h.complete}},
		{Method: http.MethodPost, Path: base + "/:step_id/assignee-override", Phase: 1, Handlers: []gin.HandlerFunc{h.override}},
	}
}

func (h *stepHandlers) list(c *gin.Context) {
	tid, sid, ok := stagePath(c)
	if !ok {
		return
	}
	steps, err := h.Steps.List(c.Request.Context(), web.Caller(c), tid, sid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(steps))
	for i, s := range steps {
		items[i] = stepJSON(s.ID, s.NodeKey, s.Status, s.DueAt, s.Holders, s.RecordVersion)
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// stepTarget reads the path, the body and its idempotency key.
func stepTarget(c *gin.Context, req any) (tid, sid, step uuid.UUID, body []byte, ok bool) {
	tid, sid, ok = stagePath(c)
	if !ok {
		return
	}
	step, err := uuid.Parse(c.Param("step_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.StepNotFound, ""))
		return tid, sid, step, nil, false
	}
	body, err = web.ReadBody(c)
	if err == nil {
		err = web.DecodeJSON(body, req)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return tid, sid, step, nil, false
	}
	return tid, sid, step, body, true
}

func (h *stepHandlers) complete(c *gin.Context) {
	var req struct {
		Outcome       *string        `json:"outcome"`
		Result        map[string]any `json:"result"`
		RecordVersion *int64         `json:"record_version"`
	}
	tid, sid, step, body, ok := stepTarget(c, &req)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err == nil {
		err = web.Fields(web.Required("outcome", req.Outcome, 100), requiredVersion(req.RecordVersion))
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	task, completed, err := h.Steps.Complete(c.Request.Context(), web.Caller(c), key, tid, sid, step, *req.Outcome, req.Result,
		*req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var holders []uuid.UUID
	for _, a := range task.Assignments {
		if a.Active {
			holders = append(holders, a.UserID)
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"step":      stepJSON(task.ID, task.NodeKey, task.Status, nil, holders, task.RecordVersion),
		"completed": completed,
	})
}

func (h *stepHandlers) override(c *gin.Context) {
	var req struct {
		NewUserID     *uuid.UUID `json:"new_user_id"`
		Reason        *string    `json:"reason"`
		RecordVersion *int64     `json:"record_version"`
	}
	tid, sid, step, body, ok := stepTarget(c, &req)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err == nil {
		var missing *errcode.FieldError
		if req.NewUserID == nil {
			missing = &errcode.FieldError{Field: "new_user_id", Message: "is required"}
		}
		err = web.Fields(missing, web.Optional("reason", req.Reason, 500), requiredVersion(req.RecordVersion))
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	reason := ""
	if req.Reason != nil {
		reason = *req.Reason
	}
	previous, err := h.Steps.Override(c.Request.Context(), web.Caller(c), key, tid, sid, step, *req.NewUserID, reason, *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"step_id": step, "previous_user_id": previous, "new_user_id": *req.NewUserID})
}

func requiredVersion(v *int64) *errcode.FieldError {
	if v == nil {
		return &errcode.FieldError{Field: "record_version", Message: "is required"}
	}
	return nil
}

func stepJSON(id uuid.UUID, node, status string, due *time.Time, holders []uuid.UUID, version int64) gin.H {
	if holders == nil {
		holders = []uuid.UUID{}
	}
	return gin.H{
		"step_id": id, "node_key": node, "department_id": nil, "status": status, "due_at": web.Time(due),
		"assignee_user_ids": holders, "record_version": version,
	}
}
