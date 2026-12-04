// Package commercial holds the HTTP handlers of the Commercial Records module (LLD §5.2.6).
package commercial

import (
	"fmt"
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type Services struct {
	Compliance *svccomm.Compliance
	Settings   *svccomm.Settings
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	c, t := &complianceHandlers{svc: s.Compliance}, &settingsHandlers{svc: s.Settings}
	return web.Routes{User: slices.Concat(c.routes(), t.routes())}
}

// pathIDs reads the named path parameters; a malformed one answers its not-found code.
func pathIDs(c *gin.Context, names ...string) ([]uuid.UUID, bool) {
	codes := map[string]errcode.Code{"tender_id": errcode.TenderNotFound, "item_id": errcode.ComplianceItemNotFound}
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

func fieldAt(list string, i int, field string) string {
	return fmt.Sprintf("%s[%d].%s", list, i, field)
}
