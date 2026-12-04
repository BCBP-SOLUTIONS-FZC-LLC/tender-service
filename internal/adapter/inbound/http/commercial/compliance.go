package commercial

import (
	"context"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

const (
	fieldKeyMax = 200
	textMax     = 5000
)

type complianceHandlers struct {
	svc *svccomm.Compliance
}

func (h *complianceHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/compliance-items"
	item := base + "/:item_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: item, Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: item, Phase: 1, Handlers: []gin.HandlerFunc{h.update}},
		{Method: http.MethodPost, Path: item + "/withdraw", Phase: 1, Handlers: []gin.HandlerFunc{h.withdraw}},
		{Method: http.MethodPost, Path: item + "/restore", Phase: 1, Handlers: []gin.HandlerFunc{h.restore}},
	}
}

func queryBool(c *gin.Context, name string, bad *[]*errcode.FieldError) *bool {
	raw, ok := c.GetQuery(name)
	if !ok {
		return nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		*bad = append(*bad, &errcode.FieldError{Field: name, Message: "is not true or false"})
		return nil
	}
	return &v
}

func (h *complianceHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portcomm.ComplianceFilter{Limit: web.ParseLimit(c, &bad), FromContractReview: queryBool(c, "from_contract_review", &bad)}
	if inc := queryBool(c, "include_withdrawn", &bad); inc != nil {
		f.IncludeWithdrawn = *inc
	}
	if s := c.Query("statement"); s != "" {
		st := commercial.Statement(s)
		if !st.Valid() {
			bad = append(bad, &errcode.FieldError{Field: "statement", Message: "is not complies, deviates or clarifies"})
		}
		f.Statement = &st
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
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, it := range page {
		items[i] = itemJSON(it)
	}
	var next *string
	if more {
		cursor := web.EncodeID(page[len(page)-1].ID)
		next = &cursor
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *complianceHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "item_id")
	if !ok {
		return
	}
	it, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(it))
}

type createBody struct {
	FromContractReview   *bool      `json:"from_contract_review"`
	FieldKey             *string    `json:"field_key"`
	PackageID            *uuid.UUID `json:"package_id"`
	Statement            *string    `json:"statement"`
	PositionResult       *string    `json:"position_result"`
	Handling             *string    `json:"handling"`
	SectionID            *uuid.UUID `json:"section_id"`
	ClarificationItemID  *uuid.UUID `json:"clarification_item_id"`
	Requirement          *string    `json:"requirement"`
	CompanyStatement     *string    `json:"company_statement"`
	QualificationWording *string    `json:"qualification_wording"`
}

func (h *complianceHandlers) create(c *gin.Context) {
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
	bad := []*errcode.FieldError{
		web.Required("requirement", req.Requirement, textMax), textField("company_statement", req.CompanyStatement),
		textField("qualification_wording", req.QualificationWording), keyField(req.FieldKey),
		enumField("position_result", req.PositionResult, commercial.ValidResult),
		enumField("handling", req.Handling, commercial.ValidHandling),
	}
	if req.FromContractReview == nil {
		bad = append(bad, &errcode.FieldError{Field: "from_contract_review", Message: "is required"})
	}
	if req.Statement == nil || !commercial.Statement(*req.Statement).Valid() {
		bad = append(bad, &errcode.FieldError{Field: "statement", Message: "is not complies, deviates or clarifies"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	it, _, err := h.svc.Create(c.Request.Context(), web.Caller(c), key, ids[0], svccomm.NewItem{
		FromContractReview: *req.FromContractReview, FieldKey: req.FieldKey, PackageID: req.PackageID, Statement: commercial.Statement(*req.Statement),
		PositionResult: req.PositionResult, Handling: req.Handling, SectionID: req.SectionID, ClarificationItemID: req.ClarificationItemID,
		Text: commercial.Text{Requirement: *req.Requirement, CompanyStatement: req.CompanyStatement, QualificationWording: req.QualificationWording},
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, itemJSON(it))
}

type updateBody struct {
	RecordVersion *int64 `json:"record_version"`
	commercial.ItemPatch
}

func (h *complianceHandlers) update(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "item_id")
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
	bad := []*errcode.FieldError{
		textField("company_statement", req.CompanyStatement.Value), textField("qualification_wording", req.QualificationWording.Value),
		keyField(req.FieldKey.Value), enumField("position_result", req.PositionResult.Value, commercial.ValidResult),
		enumField("handling", req.Handling.Value, commercial.ValidHandling),
	}
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if req.Requirement != nil {
		bad = append(bad, web.Required("requirement", req.Requirement, textMax))
	}
	if req.Statement != nil && !req.Statement.Valid() {
		bad = append(bad, &errcode.FieldError{Field: "statement", Message: "is not complies, deviates or clarifies"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	it, err := h.svc.Update(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion, req.ItemPatch)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(it))
}

func (h *complianceHandlers) withdraw(c *gin.Context) {
	h.toggle(c, h.svc.Withdraw)
}

func (h *complianceHandlers) restore(c *gin.Context) {
	h.toggle(c, h.svc.Restore)
}

func (h *complianceHandlers) toggle(c *gin.Context, act func(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, version int64) (commercial.Item, error)) {
	ids, ok := pathIDs(c, "tender_id", "item_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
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
	it, err := act(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(it))
}

// textField checks wording that may be empty.
func textField(field string, s *string) *errcode.FieldError {
	if s == nil {
		return nil
	}
	return web.CheckText(field, *s, textMax)
}

func keyField(s *string) *errcode.FieldError {
	if s == nil {
		return nil
	}
	return web.CheckText("field_key", *s, fieldKeyMax)
}

func enumField(field string, s *string, valid func(string) bool) *errcode.FieldError {
	if s == nil || valid(*s) {
		return nil
	}
	return &errcode.FieldError{Field: field, Message: "is not one of the allowed values"}
}

func itemJSON(it commercial.Item) gin.H {
	return gin.H{
		"id": it.ID, "tender_id": it.TenderID, "from_contract_review": it.FromContractReview, "field_key": it.FieldKey,
		"package_id": it.PackageID, "statement": it.Statement, "position_result": it.PositionResult, "handling": it.Handling,
		"section_id": it.SectionID, "clarification_item_id": it.ClarificationItemID, "requirement": it.Text.Requirement,
		"company_statement": it.Text.CompanyStatement, "qualification_wording": it.Text.QualificationWording,
		"recorded_by_user_id": it.RecordedBy, "withdrawn_at": web.Time(it.WithdrawnAt), "withdrawn_by_user_id": it.WithdrawnBy,
		"record_version": it.RecordVersion, "updated_at": web.Time(&it.UpdatedAt),
	}
}
