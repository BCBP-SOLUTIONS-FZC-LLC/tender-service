package authoring

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

type commentHandlers struct {
	svc *svcauth.Authoring
}

func (h *commentHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/sections/:section_id/comments"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.add}},
		{Method: http.MethodPatch, Path: base + "/:comment_id", Phase: 1, Handlers: []gin.HandlerFunc{h.patch}},
	}
}

func (h *commentHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portauth.CommentFilter{Limit: web.ParseLimit(c, &bad), ContentVersionID: web.QueryUUID(c, "content_version_id", &bad)}
	if raw, given := c.GetQuery("resolved"); given {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			bad = append(bad, &errcode.FieldError{Field: "resolved", Message: "is not a boolean"})
		}
		f.Resolved = &b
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
	page, err := h.svc.Comments(c.Request.Context(), web.Caller(c), ids[0], ids[1], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, v := range page.Items {
		items[i] = commentViewJSON(v)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(page.Next)})
}

func (h *commentHandlers) add(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "section_id")
	if !ok {
		return
	}
	var req struct {
		commentJSON
		ContentVersionID *uuid.UUID `json:"content_version_id"`
		ParentCommentID  *uuid.UUID `json:"parent_comment_id"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	in := comments("", []commentJSON{req.commentJSON}, &bad)
	if len(in) == 0 {
		web.AbortWithError(c, web.Fields(bad...))
		return
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.AddComment(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.NewComment{
		CommentInput: in[0], ContentVersionID: req.ContentVersionID, ParentID: req.ParentCommentID,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, commentViewJSON(v))
}

func (h *commentHandlers) patch(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	cid, err := uuid.Parse(c.Param("comment_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.CommentNotFound, ""))
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Resolved      *bool  `json:"resolved"`
		RecordVersion *int64 `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var missing []*errcode.FieldError
	if req.Resolved == nil {
		missing = append(missing, &errcode.FieldError{Field: "resolved", Message: "is required"})
	}
	if req.RecordVersion == nil {
		missing = append(missing, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if err := web.Fields(missing...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.SetResolved(c.Request.Context(), web.Caller(c), ids[0], ids[1], cid, *req.Resolved, *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, commentViewJSON(v))
}

func commentViewJSON(v svcauth.CommentView) gin.H {
	var pos any
	if len(v.Position) > 0 {
		pos = v.Position
	}
	return gin.H{
		"id": v.ID, "content_version_id": v.ContentVersionID, "parent_comment_id": v.ParentID, "review_outcome_id": v.OutcomeID,
		"author_subject_id": v.AuthorID, "system_authored": v.SystemAuthored, "body": v.Body, "quoted_passage": v.Quote,
		"passage_position": pos, "resolved_by_subject_id": v.ResolvedBy, "resolved_at": web.Time(v.ResolvedAt),
		"record_version": v.RecordVersion, "created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

type commentJSON struct {
	Body     *string         `json:"body"`
	Quote    *string         `json:"quoted_passage"`
	Position json.RawMessage `json:"passage_position"`
}

func comments(field string, in []commentJSON, bad *[]*errcode.FieldError) []svcauth.CommentInput {
	out := make([]svcauth.CommentInput, 0, len(in))
	if field != "" {
		field += "."
	}
	for _, c := range in {
		if fe := web.Required(field+"body", c.Body, 20000); fe != nil {
			*bad = append(*bad, fe)
			continue
		}
		if fe := web.Optional(field+"quoted_passage", c.Quote, 2000); fe != nil {
			*bad = append(*bad, fe)
		}
		if pos := bytes.TrimSpace(c.Position); len(pos) > 0 && !bytes.Equal(pos, []byte("null")) && pos[0] != '{' {
			*bad = append(*bad, &errcode.FieldError{Field: field + "passage_position", Message: "is a JSON object"})
			continue
		}
		out = append(out, svcauth.CommentInput{Body: *c.Body, Quote: c.Quote, Position: c.Position})
	}
	return out
}
