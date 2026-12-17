package authoring

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

type assignHandlers struct {
	svc *svcauth.Authoring
}

func (h *assignHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodPatch, Path: "/tenders/:tender_id/deliverables/:deliverable_id", Phase: 1, Handlers: []gin.HandlerFunc{h.assign}},
	}
}

func (h *assignHandlers) assign(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "deliverable_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	edit, err := decodeAssignment(body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, err := h.svc.Assign(c.Request.Context(), web.Caller(c), ids[0], ids[1], edit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := deliverableJSON(svcauth.DeliverableView{Deliverable: d})
	delete(out, "section_counts")
	c.JSON(http.StatusOK, out)
}

// decodeAssignment tells a field the request leaves out, which keeps its value, from a null one, which clears it.
func decodeAssignment(body []byte) (authoring.Assignment, error) {
	var raw map[string]json.RawMessage
	if err := web.DecodeJSON(body, &raw); err != nil {
		return authoring.Assignment{}, err
	}
	var a authoring.Assignment
	var version *int64
	var bad []*errcode.FieldError
	fields := map[string]any{"owner_user_id": &a.Owner.Value, "due_at": &a.Due.Value, "record_version": &version}
	for name, value := range raw {
		dst, known := fields[name]
		if !known {
			bad = append(bad, &errcode.FieldError{Field: name, Message: "is not a field of the request"})
		} else if json.Unmarshal(value, dst) != nil {
			bad = append(bad, &errcode.FieldError{Field: name, Message: "has the wrong type"})
		}
	}
	_, a.Owner.Set = raw["owner_user_id"]
	_, a.Due.Set = raw["due_at"]
	if !a.Owner.Set && !a.Due.Set {
		bad = append(bad, &errcode.FieldError{Field: "owner_user_id", Message: "or due_at is required"})
	}
	if version == nil && !slices.ContainsFunc(bad, func(e *errcode.FieldError) bool { return e.Field == "record_version" }) {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	} else if version != nil {
		a.RecordVersion = *version
	}
	slices.SortFunc(bad, func(x, y *errcode.FieldError) int { return strings.Compare(x.Field, y.Field) })
	return a, web.Fields(bad...)
}
