// Package sealing holds the HTTP handlers of the Sealing and Decisions module (LLD §5.2.4).
package sealing

import (
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

type Services struct {
	Decisions   *svcseal.Decisions
	Artifacts   *svcseal.ArtifactService
	Responses   *svcseal.Responses
	Risk        *svcseal.Risk
	Submissions *svcseal.Submissions
	Packages    PackageWriter
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	d := &decisionHandlers{svc: s.Decisions}
	a := &artifactHandlers{svc: s.Artifacts}
	r := &responseHandlers{svc: s.Responses}
	k := &riskHandlers{svc: s.Risk}
	m := &submissionHandlers{svc: s.Submissions, packages: s.Packages}
	return web.Routes{User: slices.Concat(d.routes(), a.routes(), r.routes(), k.routes(), m.routes())}
}

// pathIDs reads the named path parameters; a malformed one answers its not-found code.
func pathIDs(c *gin.Context, names ...string) ([]uuid.UUID, bool) {
	codes := map[string]errcode.Code{"tender_id": errcode.TenderNotFound, "decision_id": errcode.DecisionNotFound,
		"deliverable_id": errcode.DeliverableNotFound, "artifact_id": errcode.ArtifactNotFound, "response_id": errcode.ResponseNotFound,
		"submission_id": errcode.SubmissionNotFound, "package_id": errcode.PackageNotFound}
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

// nextCursor is the next_cursor of a page: the encoded cursor when more rows follow, JSON null on the last page (§5.1).
func nextCursor(more bool, encode func() string) *string {
	if !more {
		return nil
	}
	s := encode()
	return &s
}
