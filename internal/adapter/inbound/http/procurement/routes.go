// Package procurement holds the HTTP handlers of the Procurement and Registers module (LLD §5.2.5).
package procurement

import (
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
)

type Services struct {
	Packages  *svcproc.Packages
	WorkLists *svcproc.WorkLists
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	p := &packageHandlers{svc: s.Packages}
	w := &workListHandlers{svc: s.WorkLists}
	return web.Routes{User: slices.Concat(p.routes(), p.moveRoutes(), w.routes())}
}

// pathIDs reads the named path parameters; a malformed one answers its not-found code.
func pathIDs(c *gin.Context, names ...string) ([]uuid.UUID, bool) {
	codes := map[string]errcode.Code{"tender_id": errcode.TenderNotFound, "package_id": errcode.PackageNotFound}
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
