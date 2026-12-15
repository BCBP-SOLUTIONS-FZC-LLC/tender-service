package procurement

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
)

type workListHandlers struct {
	svc *svcproc.WorkLists
}

func (h *workListHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenders/:tender_id/proposed-vendor-issues", Phase: 2, Handlers: []gin.HandlerFunc{h.proposedIssues}},
		{Method: http.MethodGet, Path: "/work-lists/procurement", Phase: 2, Handlers: []gin.HandlerFunc{h.workList}},
	}
}

const (
	workListMaxLimit = 50
	horizonMaxHours  = 168
)

type cursorBody struct {
	Kind       string    `json:"k"`
	At         time.Time `json:"r"`
	DocumentID uuid.UUID `json:"d"`
	PackageID  uuid.UUID `json:"p"`
}

func encodeCursor(c *procurement.Cursor) *string {
	if c == nil {
		return nil
	}
	raw, _ := json.Marshal(cursorBody{Kind: c.Kind, At: c.At, DocumentID: c.DocumentID, PackageID: c.PackageID})
	s := base64.RawURLEncoding.EncodeToString(raw)
	return &s
}

// decodeCursor reads the cursor query parameter; a missing cursor is nil and a malformed one is INVALID_CURSOR.
func decodeCursor(c *gin.Context, kinds ...string) (*procurement.Cursor, error) {
	s := c.Query("cursor")
	if s == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	var b cursorBody
	if err != nil || json.Unmarshal(raw, &b) != nil {
		return nil, errcode.New(errcode.InvalidCursor, "")
	}
	cur := procurement.Cursor{Kind: b.Kind, At: b.At, DocumentID: b.DocumentID, PackageID: b.PackageID}
	if !cur.Valid() {
		return nil, errcode.New(errcode.InvalidCursor, "")
	}
	for _, k := range kinds {
		if cur.Kind == k {
			return &cur, nil
		}
	}
	return nil, errcode.New(errcode.InvalidCursor, "")
}

func (h *workListHandlers) proposedIssues(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	after, err := decodeCursor(c, procurement.KindProposedIssue)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items, next, err := h.svc.ProposedIssues(c.Request.Context(), web.Caller(c), ids[0], after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := make([]gin.H, len(items))
	for i, it := range items {
		out[i] = proposedIssueJSON(it)
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "next_cursor": encodeCursor(next)})
}

func (h *workListHandlers) workList(c *gin.Context) {
	var bad []*errcode.FieldError
	q := procurement.WorkQuery{Issues: true, Closing: true, Limit: workListMaxLimit}
	switch c.Query("kind") {
	case "":
	case procurement.KindProposedIssue:
		q.Closing = false
	case procurement.KindClosingPackage:
		q.Issues = false
	default:
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not proposed_issue or closing_package"})
	}
	if raw := c.Query("horizon_hours"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > horizonMaxHours {
			bad = append(bad, &errcode.FieldError{Field: "horizon_hours", Message: "is not between 1 and 168"})
		} else {
			q.Horizon = time.Duration(n) * time.Hour
		}
	}
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > workListMaxLimit {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 50"})
		} else {
			q.Limit = n
		}
	}
	after, err := decodeCursor(c, procurement.KindProposedIssue, procurement.KindClosingPackage)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	q.After = after
	items, next, err := h.svc.WorkList(c.Request.Context(), web.Caller(c), q)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := make([]gin.H, len(items))
	for i, it := range items {
		out[i] = workItemJSON(it)
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "next_cursor": encodeCursor(next)})
}

func proposedIssueJSON(it procurement.WorkItem) gin.H {
	out := gin.H{
		"document_version_id": it.DocumentVersionID, "received_at": web.Time(&it.ReceivedAt), "tender_id": it.TenderID,
		"tender_title": it.TenderTitle, "package_id": it.PackageID, "package_name": it.PackageName, "round": it.Round,
		"package_state": it.PackageState, "unconfirmed_flag": it.Flagged,
	}
	if it.DocumentName != "" {
		out["document_name"] = it.DocumentName
	}
	if it.OfferDueAt != nil {
		out["offer_due_at"] = web.Time(it.OfferDueAt)
	}
	return out
}

func workItemJSON(it procurement.WorkItem) gin.H {
	out := gin.H{
		"kind": it.Kind, "tender_id": it.TenderID, "tender_title": it.TenderTitle, "package_id": it.PackageID,
		"package_name": it.PackageName, "round": it.Round, "flagged": it.Flagged,
	}
	if it.OfferDueAt != nil {
		out["due_at"] = web.Time(it.OfferDueAt)
	}
	if it.Kind == procurement.KindProposedIssue {
		out["document_version_id"] = it.DocumentVersionID
	} else {
		out["outstanding_count"] = it.Outstanding
	}
	return out
}
