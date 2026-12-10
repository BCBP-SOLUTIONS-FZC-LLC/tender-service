package authoring

import (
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

const maxCapability = 128

var questionStates = []string{"open", "yes", "declined"}

// participationHandlers serve participation questions, drafting preferences and the addendum queue (§7.3.29,
// §7.3.23, §5.2.3.7).
type participationHandlers struct {
	svc *svcauth.Authoring
}

func (h *participationHandlers) routes() []web.Route {
	q := "/tenders/:tender_id/participation-questions"
	return []web.Route{
		{Method: http.MethodGet, Path: q, Phase: 1, Handlers: []gin.HandlerFunc{h.questions}},
		{Method: http.MethodPost, Path: q + "/:question_id/answer", Phase: 1, Handlers: []gin.HandlerFunc{h.answer}},
		{Method: http.MethodGet, Path: "/drafting-preferences", Phase: 1, Handlers: []gin.HandlerFunc{h.preferences}},
		{Method: http.MethodPut, Path: "/drafting-preferences/:capability", Phase: 1, Handlers: []gin.HandlerFunc{h.setPreference}},
		{Method: http.MethodDelete, Path: "/drafting-preferences/:capability", Phase: 1, Handlers: []gin.HandlerFunc{h.removePreference}},
		{Method: http.MethodGet, Path: "/addendum-reviews", Phase: 1, Handlers: []gin.HandlerFunc{h.addenda}},
	}
}

func (h *participationHandlers) questions(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portauth.QuestionFilter{Limit: web.ParseLimit(c, &bad), StageID: web.QueryUUID(c, "stage_id", &bad)}
	if s := queryEnum(c, "state", questionStates, &bad); s != nil {
		st := authoring.QuestionState(*s)
		f.State = &st
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	f.After = after
	rows, next, err := h.svc.Questions(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(rows))
	for i, v := range rows {
		items[i] = questionJSON(v)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(next)})
}

func (h *participationHandlers) answer(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	qid, err := uuid.Parse(c.Param("question_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.ParticipationQuestionNotFound, ""))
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
		InputRequired *bool  `json:"input_required"`
		RecordVersion *int64 `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(required("input_required", req.InputRequired != nil), required("record_version", req.RecordVersion != nil)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, completion, err := h.svc.AnswerQuestion(c.Request.Context(), web.Caller(c), key, ids[0], qid, *req.InputRequired, *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := questionJSON(v)
	out["step_completion"] = completion
	c.JSON(http.StatusOK, out)
}

func questionJSON(v svcauth.QuestionView) gin.H {
	out := gin.H{
		"id": v.ID, "stage_id": v.StageID, "package_id": v.PackageID, "deliverable_key": v.DeliverableKey, "title": v.Plan.Title,
		"department_id": v.DepartmentID, "state": v.State, "answered_by_user_id": v.AnsweredBy, "answered_at": web.Time(v.AnsweredAt),
		"deliverable_id": v.DeliverableID, "task_id": v.TaskID, "due_at": web.Time(v.DueAt), "record_version": v.RecordVersion,
	}
	if v.State == authoring.QuestionOpen && v.Overdue != nil {
		out["overdue"] = *v.Overdue
	}
	return out
}

func (h *participationHandlers) preferences(c *gin.Context) {
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	var capability *string
	if raw, given := c.GetQuery("capability"); given {
		capability = &raw
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	rows, next, err := h.svc.Preferences(c.Request.Context(), web.Caller(c), capability, after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(rows))
	for i, p := range rows {
		items[i] = preferenceJSON(p)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(next)})
}

func capabilityOf(c *gin.Context) (string, bool) {
	capability := c.Param("capability")
	if capability == "" {
		web.AbortWithError(c, web.Validation("capability", "is required"))
		return "", false
	}
	if bad := web.CheckText("capability", capability, maxCapability); bad != nil {
		web.AbortWithError(c, web.Fields(bad))
		return "", false
	}
	return capability, true
}

func (h *participationHandlers) setPreference(c *gin.Context) {
	capability, ok := capabilityOf(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Automation *bool `json:"automation"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.Automation == nil {
		web.AbortWithError(c, web.Validation("automation", "is required"))
		return
	}
	p, err := h.svc.SetPreference(c.Request.Context(), web.Caller(c), capability, *req.Automation)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, preferenceJSON(p))
}

func (h *participationHandlers) removePreference(c *gin.Context) {
	capability, ok := capabilityOf(c)
	if !ok {
		return
	}
	if err := h.svc.RemovePreference(c.Request.Context(), web.Caller(c), capability); err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func preferenceJSON(p authoring.Preference) gin.H {
	return gin.H{
		"capability": p.Capability, "automation": p.Automation, "record_version": p.RecordVersion,
		"updated_at": p.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func (h *participationHandlers) addenda(c *gin.Context) {
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	tenderID := web.QueryUUID(c, "tender_id", &bad)
	cur, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var after svcauth.AddendumCursor
	if cur != nil {
		after = svcauth.AddendumCursor{At: cur.At, ID: cur.ID}
	}
	rows, next, err := h.svc.AddendumQueue(c.Request.Context(), web.Caller(c), tenderID, after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(rows))
	for i, r := range rows {
		items[i] = gin.H{
			"tender_id": r.TenderID, "tender_title": r.TenderTitle, "document_id": r.DocumentID, "version_id": r.VersionID,
			"version_no": r.VersionNo, "name": r.Name, "document_role": r.DocumentRole,
			"received_at": r.ReceivedAt.UTC().Format(time.RFC3339Nano), "reasons": r.Reasons,
		}
	}
	var nextCursor *string
	if next != nil {
		s := web.EncodeCursor(next.At, next.ID)
		nextCursor = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": nextCursor})
}
