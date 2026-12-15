package commercial

import (
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

const (
	securityPartyMax = 300
	securityKeyMax   = 200
)

type securityHandlers struct {
	svc *svccomm.Securities
}

func (h *securityHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/securities"
	item := base + "/:security_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: base + "/coverage", Phase: 2, Handlers: []gin.HandlerFunc{h.coverage}},
		{Method: http.MethodGet, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.update}},
		{Method: http.MethodPost, Path: item + "/status", Phase: 2, Handlers: []gin.HandlerFunc{h.setStatus}},
	}
}

func (h *securityHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portcomm.SecurityFilter{Limit: web.ParseLimit(c, &bad)}
	if raw := c.Query("kind"); raw != "" {
		k := commercial.SecurityKind(raw)
		if !k.Valid() {
			bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a security kind"})
		}
		f.Kind = &k
	}
	if raw := c.Query("status"); raw != "" {
		st := commercial.SecurityStatus(raw)
		if !st.Valid() {
			bad = append(bad, &errcode.FieldError{Field: "status", Message: "is not a security status"})
		}
		f.Status = &st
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
	for i, s := range page {
		items[i] = securityJSON(s)
	}
	var next *string
	if more {
		s := web.EncodeID(page[len(page)-1].ID)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *securityHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "security_id")
	if !ok {
		return
	}
	s, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, securityJSON(s))
}

func (h *securityHandlers) coverage(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	cov, err := h.svc.Coverage(c.Request.Context(), web.Caller(c), ids[0])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(cov.Items))
	for i, it := range cov.Items {
		items[i] = gin.H{"security_id": it.SecurityID, "kind": it.Kind, "status": it.Status, "covers": it.Covers, "days_remaining": it.DaysRemaining}
		setIf(items[i], "valid_until", it.ValidUntil)
		setIf(items[i], "must_cover_until", it.MustCoverUntil)
	}
	c.JSON(http.StatusOK, gin.H{"all_covered": cov.AllCovered, "securities": items})
}

// securityFieldsBody holds the descriptive fields a creation and an update share.
type securityFieldsBody struct {
	Amount        *string `json:"amount"`
	Currency      *string `json:"currency"`
	Beneficiary   *string `json:"beneficiary"`
	Issuer        *string `json:"issuer"`
	RequiredForm  *string `json:"required_form"`
	RequiredUntil *string `json:"required_until"`
	DueOn         *string `json:"due_on"`
	ReturnableKey *string `json:"returnable_key"`
}

func (b securityFieldsBody) check() []*errcode.FieldError {
	bad := []*errcode.FieldError{
		securityText("beneficiary", b.Beneficiary, securityPartyMax), securityText("issuer", b.Issuer, securityPartyMax),
		securityText("required_form", b.RequiredForm, securityPartyMax), securityText("returnable_key", b.ReturnableKey, securityKeyMax),
		dateField("required_until", b.RequiredUntil), dateField("due_on", b.DueOn),
	}
	if b.Amount != nil && !commercial.PositiveMoney(*b.Amount) {
		bad = append(bad, &errcode.FieldError{Field: "amount", Message: "is not an amount above zero with at most two decimals"})
	}
	if b.Currency != nil && !commercial.ValidCurrency(*b.Currency) {
		bad = append(bad, &errcode.FieldError{Field: "currency", Message: "is not an ISO 4217 code"})
	}
	return bad
}

func (b securityFieldsBody) fields() commercial.SecurityFields {
	return commercial.SecurityFields{
		Amount: b.Amount, Currency: b.Currency, Beneficiary: b.Beneficiary, Issuer: b.Issuer, RequiredForm: b.RequiredForm,
		RequiredUntil: b.RequiredUntil, DueOn: b.DueOn, ReturnableKey: b.ReturnableKey,
	}
}

type securityCreateBody struct {
	Kind *string `json:"kind"`
	securityFieldsBody
}

func (h *securityHandlers) create(c *gin.Context) {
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
	var req securityCreateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := req.check()
	if req.Kind == nil || !commercial.SecurityKind(*req.Kind).Valid() {
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a security kind"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, _, err := h.svc.Create(c.Request.Context(), web.Caller(c), key, ids[0], svccomm.NewSecurity{
		Kind: commercial.SecurityKind(*req.Kind), Fields: req.fields(),
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, securityJSON(s))
}

type securityUpdateBody struct {
	RecordVersion *int64 `json:"record_version"`
	securityFieldsBody
}

func (h *securityHandlers) update(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "security_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req securityUpdateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := req.check()
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, err := h.svc.Update(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion, req.fields())
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, securityJSON(s))
}

type securityStatusBody struct {
	RecordVersion     *int64     `json:"record_version"`
	Status            *string    `json:"status"`
	DocumentVersionID *uuid.UUID `json:"document_version_id"`
	ValidUntil        *string    `json:"valid_until"`
}

var securityRouteMoves = []commercial.SecurityStatus{
	commercial.SecurityReceived, commercial.SecuritySubmitted, commercial.SecurityExtended, commercial.SecurityReleased, commercial.SecurityCancelled,
}

func (h *securityHandlers) setStatus(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "security_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req securityStatusBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := statusMoveFields(req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	s, err := h.svc.SetStatus(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.RecordVersion, svccomm.SecurityMove{
		To: commercial.SecurityStatus(*req.Status), DocumentID: req.DocumentVersionID, ValidUntil: req.ValidUntil,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, securityJSON(s))
}

// statusMoveFields checks a status move's body: the route makes five moves, and only a move that files an instrument or
// its amendment names a document and a validity end (§7.6.3 rules 3 and 7). The service refuses a filing move that
// names neither.
func statusMoveFields(req securityStatusBody) error {
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	var to commercial.SecurityStatus
	if req.Status != nil {
		to = commercial.SecurityStatus(*req.Status)
	}
	if !slices.Contains(securityRouteMoves, to) {
		bad = append(bad, &errcode.FieldError{Field: "status", Message: "is not received, submitted, extended, released or cancelled"})
	}
	bad = append(bad, dateField("valid_until", req.ValidUntil))
	if !commercial.FilesInstrument(to) {
		if req.DocumentVersionID != nil {
			bad = append(bad, &errcode.FieldError{Field: "document_version_id", Message: "is set on received and extended only"})
		}
		if req.ValidUntil != nil {
			bad = append(bad, &errcode.FieldError{Field: "valid_until", Message: "is set on received and extended only"})
		}
	}
	return web.Fields(bad...)
}

// securityText checks wording that may be empty.
func securityText(field string, s *string, max int) *errcode.FieldError {
	if s == nil {
		return nil
	}
	return web.CheckText(field, *s, max)
}

func dateField(field string, s *string) *errcode.FieldError {
	if s == nil {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, *s); err != nil {
		return &errcode.FieldError{Field: field, Message: "is not a date of the form YYYY-MM-DD"}
	}
	return nil
}

// setIf adds the field when the value is set. The spec marks no optional field of a security nullable, so an unset one is
// left out.
func setIf[T any](m gin.H, field string, v *T) {
	if v != nil {
		m[field] = *v
	}
}

func securityJSON(s commercial.Security) gin.H {
	out := gin.H{
		"id": s.ID, "tender_id": s.TenderID, "kind": s.Kind, "status": s.Status, "release_due": s.ReleaseDue,
		"record_version": s.RecordVersion, "updated_at": web.Time(&s.UpdatedAt),
	}
	setIf(out, "amount", s.Amount)
	setIf(out, "currency", s.Currency)
	setIf(out, "beneficiary", s.Beneficiary)
	setIf(out, "issuer", s.Issuer)
	setIf(out, "required_form", s.RequiredForm)
	setIf(out, "valid_until", s.ValidUntil)
	setIf(out, "required_until", s.RequiredUntil)
	setIf(out, "due_on", s.DueOn)
	setIf(out, "returnable_key", s.ReturnableKey)
	setIf(out, "document_version_id", s.DocumentVersionID)
	return out
}
