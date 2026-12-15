package commercial

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type invitationHandlers struct {
	svc *svccomm.Invitations
}

func (h *invitationHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/packages/:package_id/invitations"
	item := base + "/:invitation_id"
	return []web.Route{
		{Method: http.MethodGet, Path: "/invitations", Phase: 2, Handlers: []gin.HandlerFunc{h.history}},
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodPatch, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.setOffer}},
		{Method: http.MethodDelete, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.remove}},
		{Method: http.MethodPost, Path: item + "/status", Phase: 2, Handlers: []gin.HandlerFunc{h.setStatus}},
	}
}

// itemNotFound answers INVITATION_NOT_FOUND for a malformed Package of an invitation route, as for a Package that does
// not hold the invitation.
var itemNotFound = map[string]errcode.Code{
	"tender_id": errcode.TenderNotFound, "package_id": errcode.InvitationNotFound, "invitation_id": errcode.InvitationNotFound,
}

func itemIDs(c *gin.Context) ([]uuid.UUID, bool) {
	return pathIDsAs(c, itemNotFound, "tender_id", "package_id", "invitation_id")
}

func (h *invitationHandlers) history(c *gin.Context) {
	var bad []*errcode.FieldError
	vendor := web.QueryUUID(c, "vendor_id", &bad)
	if vendor == nil && len(bad) == 0 {
		bad = append(bad, &errcode.FieldError{Field: "vendor_id", Message: "is required"})
	}
	limit := 50
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 50 {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 50"})
		}
		limit = n
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var cursor *uuid.UUID
	if after != uuid.Nil {
		cursor = &after
	}
	page, next, err := h.svc.History(c.Request.Context(), web.Caller(c), *vendor, cursor, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, it := range page {
		items[i] = gin.H{
			"invitation_id": it.InvitationID, "tender_id": it.TenderID, "tender_title": it.TenderTitle, "package_id": it.PackageID,
			"package_name": it.PackageName, "round": it.Round, "status": it.Status, "offer_amount": it.OfferAmount,
			"offer_currency": it.OfferCurrency, "selected_at": web.Time(it.SelectedAt),
		}
	}
	var nextCursor *string
	if next != nil {
		s := web.EncodeID(*next)
		nextCursor = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": nextCursor})
}

func (h *invitationHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portcomm.InvitationFilter{Limit: web.ParseLimit(c, &bad)}
	if raw := c.Query("round"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			bad = append(bad, &errcode.FieldError{Field: "round", Message: "is not a round number"})
		}
		f.Round = n
	}
	if raw := c.Query("status"); raw != "" {
		st := commercial.InvitationStatus(raw)
		if !st.Valid() {
			bad = append(bad, &errcode.FieldError{Field: "status", Message: "is not an invitation status"})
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
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], ids[1], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, inv := range page {
		items[i] = invitationJSON(inv)
	}
	var next *string
	if more {
		s := web.EncodeID(page[len(page)-1].ID)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

type invitationAddBody struct {
	VendorID *uuid.UUID `json:"vendor_id"`
}

func (h *invitationHandlers) create(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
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
	var req invitationAddBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.VendorID == nil {
		web.AbortWithError(c, web.Validation("vendor_id", "is required"))
		return
	}
	inv, _, err := h.svc.Create(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.VendorID)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, invitationJSON(inv))
}

type invitationOfferBody struct {
	RecordVersion *int64  `json:"record_version"`
	OfferAmount   *string `json:"offer_amount"`
	OfferCurrency *string `json:"offer_currency"`
}

func (h *invitationHandlers) setOffer(c *gin.Context) {
	ids, ok := itemIDs(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req invitationOfferBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if req.OfferAmount == nil {
		bad = append(bad, &errcode.FieldError{Field: "offer_amount", Message: "is required"})
	}
	if req.OfferCurrency == nil {
		bad = append(bad, &errcode.FieldError{Field: "offer_currency", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	inv, err := h.svc.SetOffer(c.Request.Context(), web.Caller(c), ids[0], ids[1], ids[2], *req.RecordVersion, *req.OfferAmount,
		*req.OfferCurrency)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, invitationJSON(inv))
}

func (h *invitationHandlers) remove(c *gin.Context) {
	ids, ok := itemIDs(c)
	if !ok {
		return
	}
	if err := h.svc.Remove(c.Request.Context(), web.Caller(c), ids[0], ids[1], ids[2]); err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type invitationStatusBody struct {
	RecordVersion     *int64     `json:"record_version"`
	Status            *string    `json:"status"`
	WithdrawnReason   *string    `json:"withdrawn_reason"`
	DocumentVersionID *uuid.UUID `json:"document_version_id"`
}

func (h *invitationHandlers) setStatus(c *gin.Context) {
	ids, ok := itemIDs(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req invitationStatusBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := statusFields(req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	inv, err := h.svc.SetStatus(c.Request.Context(), web.Caller(c), ids[0], ids[1], ids[2], *req.RecordVersion, svccomm.StatusChange{
		To: commercial.InvitationStatus(*req.Status), WithdrawnReason: req.WithdrawnReason, DocumentID: req.DocumentVersionID,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, invitationJSON(inv))
}

var routeMoves = []commercial.InvitationStatus{
	commercial.InvitationAcknowledged, commercial.InvitationDeclined, commercial.InvitationOfferReceived, commercial.InvitationWithdrawn,
}

// statusFields checks a status move's body: the route makes four moves, a withdrawal states a person's reason and nothing
// else does, and an offer received names its document.
func statusFields(req invitationStatusBody) error {
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	var to commercial.InvitationStatus
	if req.Status != nil {
		to = commercial.InvitationStatus(*req.Status)
	}
	if !slices.Contains(routeMoves, to) {
		bad = append(bad, &errcode.FieldError{Field: "status", Message: "is not acknowledged, declined, offer_received or withdrawn"})
	}
	switch {
	case to == commercial.InvitationWithdrawn && (req.WithdrawnReason == nil || !commercial.ValidWithdrawReason(*req.WithdrawnReason)):
		bad = append(bad, &errcode.FieldError{Field: "withdrawn_reason", Message: "is not company_withdrew or vendor_withdrew"})
	case to != commercial.InvitationWithdrawn && req.WithdrawnReason != nil:
		bad = append(bad, &errcode.FieldError{Field: "withdrawn_reason", Message: "is set on withdrawn only"})
	}
	if to == commercial.InvitationOfferReceived && req.DocumentVersionID == nil {
		bad = append(bad, &errcode.FieldError{Field: "document_version_id", Message: "is required for offer_received"})
	}
	return web.Fields(bad...)
}

func invitationJSON(inv commercial.Invitation) gin.H {
	return gin.H{
		"id": inv.ID, "package_id": inv.PackageID, "vendor_id": inv.VendorID, "vendor_name": inv.VendorName,
		"vendor_archived": inv.VendorArchived, "vendor_prequalified_until": inv.VendorPrequalifiedUntil,
		"client_approval": inv.ClientApproval, "round": inv.Round, "status": inv.Status, "withdrawn_reason": inv.WithdrawnReason,
		"issued_submission_id": inv.IssuedSubmissionID, "offer_amount": inv.OfferAmount, "offer_currency": inv.OfferCurrency,
		"selected_at": web.Time(inv.SelectedAt), "record_version": inv.RecordVersion, "updated_at": web.Time(&inv.UpdatedAt),
	}
}
