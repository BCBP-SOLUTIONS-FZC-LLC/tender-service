// Package authoring holds the HTTP handlers of the Authoring and Review module (LLD §5.2.3).
package authoring

import (
	"net/http"
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type Services struct {
	Reads     *svcauth.Reads
	Authoring *svcauth.Authoring
	Log       errorLogger
}

type errorLogger interface {
	Error(msg string, fields map[string]any)
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	r := &readHandlers{reads: s.Reads, log: s.Log}
	sec := &sectionHandlers{svc: s.Authoring}
	files := &fileHandlers{svc: s.Authoring}
	review := &reviewHandlers{svc: s.Authoring}
	comments := &commentHandlers{svc: s.Authoring}
	force := &forceHandlers{svc: s.Authoring}
	assign := &assignHandlers{svc: s.Authoring}
	register := &registerHandlers{svc: s.Authoring}
	automation := &automationHandlers{svc: s.Authoring}
	participation := &participationHandlers{svc: s.Authoring}
	promotion := &promotionHandlers{svc: s.Authoring}
	return web.Routes{User: slices.Concat(r.routes(), sec.routes(), files.routes(), review.routes(), comments.routes(), force.routes(),
		assign.routes(), register.routes(), automation.routes(), participation.routes(), promotion.routes())}
}

func (h *readHandlers) routes() []web.Route {
	d := "/tenders/:tender_id/deliverables"
	sec := "/tenders/:tender_id/sections/:section_id"
	return []web.Route{
		{Method: http.MethodGet, Path: d, Phase: 1, Handlers: []gin.HandlerFunc{h.deliverables}},
		{Method: http.MethodGet, Path: d + "/:deliverable_id", Phase: 1, Handlers: []gin.HandlerFunc{h.deliverable}},
		{Method: http.MethodGet, Path: d + "/:deliverable_id/sections", Phase: 1, Handlers: []gin.HandlerFunc{h.sections}},
		{Method: http.MethodGet, Path: sec, Phase: 1, Handlers: []gin.HandlerFunc{h.section}},
		{Method: http.MethodGet, Path: sec + "/versions", Phase: 1, Handlers: []gin.HandlerFunc{h.versions}},
		{Method: http.MethodGet, Path: sec + "/versions/:version_id", Phase: 1, Handlers: []gin.HandlerFunc{h.version}},
		{Method: http.MethodGet, Path: sec + "/versions/:version_id/content", Phase: 1, Handlers: []gin.HandlerFunc{h.content}},
		{Method: http.MethodGet, Path: "/deliverable-work-items", Phase: 1, Handlers: []gin.HandlerFunc{h.workItems}},
	}
}

// pathIDs reads the named path parameters. A malformed Tender id answers TENDER_NOT_FOUND; any other
// answers its own not-found code.
func pathIDs(c *gin.Context, names ...string) ([]uuid.UUID, bool) {
	codes := map[string]errcode.Code{
		"tender_id": errcode.TenderNotFound, "deliverable_id": errcode.DeliverableNotFound,
		"section_id": errcode.SectionNotFound, "version_id": errcode.ContentVersionNotFound,
		"gap_id": errcode.GapNotFound, "clarification_id": errcode.ClarificationNotFound,
	}
	out := make([]uuid.UUID, len(names))
	for i, n := range names {
		id, err := uuid.Parse(c.Param(n))
		if err != nil {
			web.AbortWithError(c, errcode.New(codes[n], ""))
			return nil, false
		}
		out[i] = id
	}
	return out, true
}

// keyed reads the path ids, the body and its required Idempotency-Key.
func keyed(c *gin.Context, names ...string) ([]uuid.UUID, []byte, *write.Key, bool) {
	return readKeyed(c, web.IdempotencyKey, names...)
}

// optionalKeyed reads the path ids, the body and an Idempotency-Key the route does not require; without one the key is nil.
func optionalKeyed(c *gin.Context, names ...string) ([]uuid.UUID, []byte, *write.Key, bool) {
	return readKeyed(c, web.OptionalIdempotencyKey, names...)
}

func readKeyed(c *gin.Context, readKey func(*gin.Context, []byte) (*write.Key, error), names ...string) ([]uuid.UUID, []byte, *write.Key, bool) {
	ids, ok := pathIDs(c, names...)
	if !ok {
		return nil, nil, nil, false
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return nil, nil, nil, false
	}
	key, err := readKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return nil, nil, nil, false
	}
	return ids, body, key, true
}
