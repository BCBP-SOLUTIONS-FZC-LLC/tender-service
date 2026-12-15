package procurement

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
)

type postBidHandlers struct {
	svc *svcproc.PostBids
}

func (h *postBidHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/post-bid-items"
	item := base + "/:item_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.update}},
	}
}

func (h *postBidHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portproc.PostBidFilter{Limit: web.ParseLimit(c, &bad)}
	if s := c.Query("kind"); s != "" {
		k := procurement.PostBidKind(s)
		if !k.Valid() {
			bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a post-bid kind"})
		}
		f.Kind = &k
	}
	f.SubmissionID = web.QueryUUID(c, "submission_id", &bad)
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	if after != nil {
		f.AfterAt, f.AfterID = &after.At, &after.ID
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, it := range page {
		items[i] = postBidJSON(it)
	}
	var next *string
	if more {
		cursor := web.EncodeCursor(page[len(page)-1].RecordedAt, page[len(page)-1].ID)
		next = &cursor
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *postBidHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "item_id")
	if !ok {
		return
	}
	it, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, postBidJSON(it))
}

type postBidCreateBody struct {
	Kind         *string    `json:"kind"`
	Text         *string    `json:"text"`
	ParentItemID *uuid.UUID `json:"parent_item_id"`
	SubmissionID *uuid.UUID `json:"submission_id"`
	OccurredOn   *string    `json:"occurred_on"`
}

func (h *postBidHandlers) create(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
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
	var req postBidCreateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Required("text", req.Text, procurement.PostBidTextMax), dateField(req.OccurredOn)}
	switch {
	case req.Kind == nil:
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is required"})
	case !procurement.PostBidKind(*req.Kind).Valid():
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a post-bid kind"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	it, _, err := h.svc.Create(c.Request.Context(), web.Caller(c), key, ids[0], procurement.NewPostBidItem{
		Kind: procurement.PostBidKind(*req.Kind), Text: *req.Text, ParentItemID: req.ParentItemID, SubmissionID: req.SubmissionID, OccurredOn: req.OccurredOn,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, postBidJSON(it))
}

type postBidUpdateBody struct {
	RecordVersion *int64     `json:"record_version"`
	Text          *string    `json:"text"`
	ParentItemID  *uuid.UUID `json:"parent_item_id"`
	SubmissionID  *uuid.UUID `json:"submission_id"`
	OccurredOn    *string    `json:"occurred_on"`
}

func (h *postBidHandlers) update(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "item_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req postBidUpdateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Optional("text", req.Text, procurement.PostBidTextMax), dateField(req.OccurredOn)}
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	it, err := h.svc.Update(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion, procurement.PostBidPatch{
		Text: req.Text, ParentItemID: req.ParentItemID, SubmissionID: req.SubmissionID, OccurredOn: req.OccurredOn,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, postBidJSON(it))
}

// dateField refuses a date that is not YYYY-MM-DD.
func dateField(s *string) *errcode.FieldError {
	if s == nil {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, *s); err != nil {
		return &errcode.FieldError{Field: "occurred_on", Message: "is not a date"}
	}
	return nil
}

func postBidJSON(it procurement.PostBidItem) gin.H {
	return gin.H{
		"id": it.ID, "tender_id": it.TenderID, "kind": it.Kind, "parent_item_id": it.ParentItemID, "submission_id": it.SubmissionID,
		"occurred_on": it.OccurredOn, "text": it.Text, "recorded_by_user_id": it.RecordedBy, "recorded_at": web.Time(&it.RecordedAt),
		"record_version": it.RecordVersion, "updated_at": web.Time(&it.UpdatedAt),
	}
}
