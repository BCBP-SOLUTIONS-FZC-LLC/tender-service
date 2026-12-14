package commercial

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"reflect"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

const (
	organisationMax  = 300
	contactNameMax   = 200
	maxContributions = 500
)

type partnerHandlers struct {
	svc *svccomm.Partners
}

func (h *partnerHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/partners"
	item := base + "/:partner_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 2, Handlers: []gin.HandlerFunc{h.add}},
		{Method: http.MethodPatch, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.update}},
		{Method: http.MethodDelete, Path: item, Phase: 2, Handlers: []gin.HandlerFunc{h.remove}},
	}
}

func (h *partnerHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	got, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	partners := make([]gin.H, len(got.Partners))
	for i, p := range got.Partners {
		partners[i] = partnerJSON(p)
	}
	c.JSON(http.StatusOK, gin.H{"partners": partners, "company_share_pct": got.CompanyShare})
}

type contributionBody struct {
	DeliverableID *uuid.UUID `json:"deliverable_id"`
	SectionID     *uuid.UUID `json:"section_id"`
}

// shareValue keeps a share exactly as written, because the shares are summed as exact decimals (LLD §7.6.11 step 5).
type shareValue json.Number

func (s *shareValue) UnmarshalJSON(b []byte) error {
	var n json.Number
	if len(b) > 0 && b[0] == '"' || json.Unmarshal(b, &n) != nil {
		return &json.UnmarshalTypeError{Value: "string", Type: reflect.TypeOf(0.0)}
	}
	*s = shareValue(n)
	return nil
}

type partnerCreateBody struct {
	Organisation  *string             `json:"organisation"`
	SharePct      *shareValue         `json:"share_pct"`
	Lead          *bool               `json:"lead"`
	ContactName   *string             `json:"contact_name"`
	Contributions *[]contributionBody `json:"contributions"`
}

type partnerUpdateBody struct {
	EntryVersion *int64 `json:"entry_version"`
	partnerCreateBody
}

func (h *partnerHandlers) add(c *gin.Context) {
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
	var req partnerCreateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := req.check()
	if req.Organisation == nil {
		bad = append(bad, &errcode.FieldError{Field: "organisation", Message: "is required"})
	}
	if req.SharePct == nil {
		bad = append(bad, &errcode.FieldError{Field: "share_pct", Message: "is required"})
	}
	if req.Lead == nil {
		bad = append(bad, &errcode.FieldError{Field: "lead", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, _, err := h.svc.Add(c.Request.Context(), web.Caller(c), key, ids[0], svccomm.NewPartner{
		Organisation: *req.Organisation, SharePct: shareNumber(*req.SharePct), Lead: *req.Lead, ContactName: req.ContactName,
		Contributions: contributions(req.Contributions),
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, partnerJSON(p))
}

func (h *partnerHandlers) update(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "partner_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req partnerUpdateBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := req.check()
	if req.EntryVersion == nil || *req.EntryVersion < 1 {
		bad = append(bad, &errcode.FieldError{Field: "entry_version", Message: "is required and at least 1"})
	}
	if req.Organisation != nil && *req.Organisation == "" {
		bad = append(bad, &errcode.FieldError{Field: "organisation", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	patch := partnerPatch(body, req)
	p, err := h.svc.Update(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.EntryVersion, patch)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, partnerJSON(p))
}

// partnerPatch turns the update body into a patch. A contact_name of JSON null clears the contact; an absent one leaves it.
func partnerPatch(body []byte, req partnerUpdateBody) commercial.PartnerPatch {
	patch := commercial.PartnerPatch{Organisation: req.Organisation, Lead: req.Lead, ContactName: req.ContactName}
	if req.SharePct != nil {
		n := shareNumber(*req.SharePct)
		patch.SharePct = &n
	}
	if req.Contributions != nil {
		cs := contributions(req.Contributions)
		patch.Contributions = &cs
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) == nil {
		patch.ClearContactName = string(bytes.TrimSpace(raw["contact_name"])) == "null"
	}
	return patch
}

func (h *partnerHandlers) remove(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "partner_id")
	if !ok {
		return
	}
	version, err := strconv.ParseInt(c.Query("entry_version"), 10, 64)
	if err != nil || version < 1 {
		web.AbortWithError(c, web.Validation("entry_version", "is required and at least 1"))
		return
	}
	p, err := h.svc.Remove(c.Request.Context(), web.Caller(c), ids[0], ids[1], version)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, partnerJSON(p))
}

// check holds the shape rules the create and update bodies share.
func (b partnerCreateBody) check() []*errcode.FieldError {
	bad := []*errcode.FieldError{web.Optional("organisation", b.Organisation, organisationMax), web.Optional("contact_name", b.ContactName, contactNameMax)}
	if b.SharePct != nil {
		share, ok := commercial.ParseShare(json.Number(*b.SharePct))
		if !ok || share.Sign() < 0 || share.Cmp(big.NewRat(100, 1)) > 0 {
			bad = append(bad, &errcode.FieldError{Field: "share_pct", Message: "is not a decimal from 0 to 100 with at most four decimals"})
		}
	}
	if b.Contributions == nil {
		return bad
	}
	if len(*b.Contributions) > maxContributions {
		return append(bad, &errcode.FieldError{Field: "contributions", Message: fmt.Sprintf("holds more than %d items", maxContributions)})
	}
	for i, c := range *b.Contributions {
		if c.DeliverableID == nil && c.SectionID == nil {
			bad = append(bad, &errcode.FieldError{Field: fmt.Sprintf("contributions[%d]", i), Message: "names a Deliverable or a Section"})
		}
	}
	return bad
}

func shareNumber(v shareValue) json.Number { return json.Number(v) }

func contributions(in *[]contributionBody) []commercial.Contribution {
	if in == nil {
		return nil
	}
	out := make([]commercial.Contribution, len(*in))
	for i, c := range *in {
		out[i] = commercial.Contribution{DeliverableID: c.DeliverableID, SectionID: c.SectionID}
	}
	return out
}

func partnerJSON(p commercial.Partner) gin.H {
	cs := make([]gin.H, len(p.Contributions))
	for i, c := range p.Contributions {
		cs[i] = gin.H{}
		setIf(cs[i], "deliverable_id", c.DeliverableID)
		setIf(cs[i], "section_id", c.SectionID)
	}
	out := gin.H{
		"id": p.ID, "organisation": p.Organisation, "share_pct": p.SharePct, "lead": p.Lead, "contributions": cs,
		"entry_version": p.EntryVersion,
	}
	setIf(out, "contact_name", p.ContactName)
	setIf(out, "removed_by_user_id", p.RemovedBy)
	if t := web.Time(p.RemovedAt); t != nil {
		out["removed_at"] = *t
	}
	return out
}
