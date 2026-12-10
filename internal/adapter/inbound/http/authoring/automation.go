package authoring

import (
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

const maxPrompt = 4000

// automationHandlers serve Assistance drafts and Automation runs (§7.3.16 to §7.3.19).
type automationHandlers struct {
	svc *svcauth.Authoring
}

func (h *automationHandlers) routes() []web.Route {
	d := "/tenders/:tender_id/deliverables/:deliverable_id"
	run := "/tenders/:tender_id/automation-runs/:run_id"
	return []web.Route{
		{Method: http.MethodPost, Path: "/tenders/:tender_id/sections/:section_id/generations", Phase: 1, Handlers: []gin.HandlerFunc{h.draft}},
		{Method: http.MethodGet, Path: "/tenders/:tender_id/generations/:generation_id", Phase: 1, Handlers: []gin.HandlerFunc{h.generation}},
		{Method: http.MethodPost, Path: d + "/automation-runs", Phase: 1, Handlers: []gin.HandlerFunc{h.start}},
		{Method: http.MethodGet, Path: d + "/automation-runs", Phase: 1, Handlers: []gin.HandlerFunc{h.runs}},
		{Method: http.MethodPost, Path: d + "/outline-release", Phase: 1, Handlers: []gin.HandlerFunc{h.release}},
		{Method: http.MethodGet, Path: run, Phase: 1, Handlers: []gin.HandlerFunc{h.run}},
		{Method: http.MethodPost, Path: run + "/cancel", Phase: 1, Handlers: []gin.HandlerFunc{h.cancel}},
	}
}

func (h *automationHandlers) draft(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "section_id")
	if !ok {
		return
	}
	var req struct {
		UserPrompt string `json:"user_prompt"`
		Regenerate *struct {
			BaseGenerationID   string     `json:"base_generation_id"`
			BaseSectionVersion string     `json:"base_section_version"`
			OutcomeID          *uuid.UUID `json:"outcome_id"`
		} `json:"regenerate"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.CheckText("user_prompt", req.UserPrompt, maxPrompt)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	in := svcauth.GenerationRequest{Prompt: req.UserPrompt}
	if r := req.Regenerate; r != nil {
		if r.BaseGenerationID == "" || r.BaseSectionVersion == "" {
			web.AbortWithError(c, web.Validation("regenerate", "names the base generation and its Section version"))
			return
		}
		in.Regenerate = &svcauth.Regenerate{BaseGenerationID: r.BaseGenerationID, BaseSectionVersion: r.BaseSectionVersion, OutcomeID: r.OutcomeID}
	}
	stream, err := h.svc.RequestGeneration(c.Request.Context(), web.Caller(c), key.Value, ids[0], ids[1], in)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = stream.Close() }()
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Status(http.StatusOK)
	buf := make([]byte, 4096)
	for {
		n, err := stream.Read(buf)
		if n > 0 {
			if _, werr := c.Writer.Write(buf[:n]); werr != nil {
				return
			}
			c.Writer.Flush()
		}
		if err == io.EOF || err != nil {
			return
		}
	}
}

func (h *automationHandlers) generation(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	gid := c.Param("generation_id")
	if gid == "" || len(gid) > 64 {
		web.AbortWithError(c, errcode.New(errcode.GenerationNotFound, ""))
		return
	}
	p, runID, err := h.svc.GenerationProgress(c.Request.Context(), web.Caller(c), ids[0], gid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := progressJSON(p)
	out["automation_run_id"] = runID
	c.JSON(http.StatusOK, out)
}

func progressJSON(p portauth.RunState) gin.H {
	var outline any
	if p.OutlineVersion != nil {
		sections := p.OutlineSections
		if sections == nil {
			sections = []portauth.OutlineEntry{}
		}
		outline = gin.H{"version": *p.OutlineVersion, "sections": sections}
	}
	return gin.H{
		"generation_id": p.GenerationID, "run_status": p.Status, "outline_state": p.OutlineState, "stage": p.Stage,
		"sections_complete": p.SectionsComplete, "sections_total": p.SectionsTotal, "reason": p.Reason, "outline": outline,
	}
}

func (h *automationHandlers) start(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	var req struct {
		AutoRelease *bool                 `json:"auto_release_outline"`
		Recipients  []authoring.Recipient `json:"recipients"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.AutoRelease == nil {
		web.AbortWithError(c, web.Validation("auto_release_outline", "is required"))
		return
	}
	for _, r := range req.Recipients {
		if (r.Kind != "user" && r.Kind != "department") || r.ID == uuid.Nil {
			web.AbortWithError(c, web.Validation("recipients", "each names a kind of user or department and an id"))
			return
		}
	}
	v, started, err := h.svc.StartRun(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.RunStart{
		AutoRelease: *req.AutoRelease, Recipients: req.Recipients,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	status := http.StatusCreated
	if !started {
		status = http.StatusAccepted
	}
	c.JSON(status, runJSON(v))
}

func (h *automationHandlers) runs(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	rows, next, err := h.svc.Runs(c.Request.Context(), web.Caller(c), ids[0], ids[1], after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(rows))
	for i, v := range rows {
		items[i] = runJSON(v)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(next)})
}

func (h *automationHandlers) run(c *gin.Context) {
	ids, ok := runIDs(c)
	if !ok {
		return
	}
	v, err := h.svc.RunOf(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, runDetailJSON(v))
}

func runIDs(c *gin.Context) ([]uuid.UUID, bool) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return nil, false
	}
	run, err := uuid.Parse(c.Param("run_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.AutomationRunNotFound, ""))
		return nil, false
	}
	return []uuid.UUID{ids[0], run}, true
}

func (h *automationHandlers) cancel(c *gin.Context) {
	ids, ok := runIDs(c)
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
	v, err := h.svc.CancelRun(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, runJSON(v))
}

func (h *automationHandlers) release(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	var req struct {
		OutlineVersion *int `json:"outline_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.OutlineVersion == nil || *req.OutlineVersion < 1 {
		web.AbortWithError(c, web.Validation("outline_version", "is a positive integer"))
		return
	}
	v, err := h.svc.ReleaseOutline(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.OutlineVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, runJSON(v))
}

func runJSON(v svcauth.RunView) gin.H {
	out := gin.H{
		"id": v.ID, "deliverable_id": v.DeliverableID, "state": v.State(), "generation_id": v.GenerationID,
		"started_by_subject_id": v.StartedBy, "principal_id": v.PrincipalID, "auto_release_outline": v.AutoRelease,
		"outline_version": v.OutlineVersion, "outline_released_by_subject_id": v.OutlineReleasedBy,
		"outline_released_at": web.Time(v.OutlineReleasedAt), "outline_released_automatically": v.OutlineAutomatic,
		"ended_at": web.Time(v.EndedAt), "end_reason": v.EndReason, "record_version": v.RecordVersion,
		"created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	return out
}

// runDetailJSON is the single-run read, which alone carries the live progress: null when the run ended or its
// progress could not be read.
func runDetailJSON(v svcauth.RunView) gin.H {
	out := runJSON(v)
	out["progress"] = nil
	if v.Progress != nil {
		out["progress"] = progressJSON(*v.Progress)
	}
	return out
}
