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

type packageHandlers struct {
	svc *svcproc.Packages
}

func (h *packageHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/packages"
	item := base + "/:package_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.update}},
	}
}

func (h *packageHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portproc.PackageFilter{Limit: web.ParseLimit(c, &bad)}
	if s := c.Query("state"); s != "" {
		st := procurement.PackageState(s)
		if !st.Valid() {
			bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not a Package state"})
		}
		f.State = &st
	}
	after, err := web.DecodeOffset(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	if after > 0 {
		f.AfterOrdinal = &after
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, p := range page {
		items[i] = packageJSON(p, false)
	}
	var next *string
	if more {
		cursor := web.EncodeOffset(page[len(page)-1].Ordinal)
		next = &cursor
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *packageHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
	if !ok {
		return
	}
	p, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, packageJSON(p, true))
}

// IssuedPackage writes the Package a Package issue answers with, read after the issue (§7.5.2 step 10). The Sealing
// module records the issue and calls it.
func IssuedPackage(svc *svcproc.Packages) func(c *gin.Context, tenderID, packageID uuid.UUID) (gin.H, error) {
	return func(c *gin.Context, tenderID, packageID uuid.UUID) (gin.H, error) {
		p, err := svc.Get(c.Request.Context(), web.Caller(c), tenderID, packageID)
		if err != nil {
			return nil, err
		}
		return packageJSON(p, true), nil
	}
}

type createBody struct {
	Name               *string    `json:"name"`
	OwningDepartmentID *uuid.UUID `json:"owning_department_id"`
	OfferDueAt         *time.Time `json:"offer_due_at"`
	SectionID          *uuid.UUID `json:"section_id"`
}

func (h *packageHandlers) create(c *gin.Context) {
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
	var req createBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Required("name", req.Name, procurement.NameMax)}
	if req.OwningDepartmentID == nil {
		bad = append(bad, &errcode.FieldError{Field: "owning_department_id", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, _, err := h.svc.Create(c.Request.Context(), web.Caller(c), key, ids[0], procurement.NewPackage{
		Name: *req.Name, OwningDepartmentID: *req.OwningDepartmentID, OfferDueAt: req.OfferDueAt, SectionID: req.SectionID,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, packageJSON(p, true))
}

type updateBody struct {
	RecordVersion      *int64     `json:"record_version"`
	Name               *string    `json:"name"`
	OwningDepartmentID *uuid.UUID `json:"owning_department_id"`
	OfferDueAt         *time.Time `json:"offer_due_at"`
	SectionID          *uuid.UUID `json:"section_id"`
}

func (h *packageHandlers) update(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req updateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Optional("name", req.Name, procurement.NameMax)}
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, err := h.svc.Update(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion, procurement.Patch{
		Name: req.Name, OwningDepartmentID: req.OwningDepartmentID, OfferDueAt: req.OfferDueAt, SectionID: req.SectionID,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, packageJSON(p, true))
}

// packageJSON writes a Package; the issues are written on the single-record reads only.
func packageJSON(p procurement.Package, withIssues bool) gin.H {
	out := gin.H{
		"id": p.ID, "tender_id": p.TenderID, "ordinal": p.Ordinal, "name": p.Name, "owning_department_id": p.OwningDepartmentID,
		"state": p.State, "round": p.Round, "offer_due_at": web.Time(p.OfferDueAt), "section_id": p.SectionID,
		"abandon_reason": p.AbandonReason, "invited_count": p.Invited, "responded_count": p.Responded,
		"outstanding_count": p.Outstanding, "record_version": p.RecordVersion, "updated_at": web.Time(&p.UpdatedAt),
	}
	if withIssues {
		issues := make([]gin.H, len(p.Issues))
		for i, is := range p.Issues {
			issues[i] = gin.H{
				"submission_id": is.SubmissionID, "sent_at": web.Time(&is.SentAt), "channel": is.Channel,
				"about_document_version_id": is.AboutDocumentVersionID,
			}
		}
		out["issues"] = issues
	}
	return out
}
