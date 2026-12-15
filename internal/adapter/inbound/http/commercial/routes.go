// Package commercial holds the HTTP handlers of the Commercial Records module (LLD §5.2.6).
package commercial

import (
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type Services struct {
	Compliance  *svccomm.Compliance
	Settings    *svccomm.Settings
	Invitations *svccomm.Invitations
	Securities  *svccomm.Securities
	Pricing     *svccomm.Pricing
	Outcomes    *svccomm.Outcomes
	Partners    *svccomm.Partners
	Packaging   *svccomm.Packaging
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	c, t, i := &complianceHandlers{svc: s.Compliance}, &settingsHandlers{svc: s.Settings}, &invitationHandlers{svc: s.Invitations}
	sec, pr, oc := &securityHandlers{svc: s.Securities}, &pricingHandlers{svc: s.Pricing}, &outcomeHandlers{svc: s.Outcomes}
	pa, pk := &partnerHandlers{svc: s.Partners}, &packagingHandlers{svc: s.Packaging}
	return web.Routes{User: slices.Concat(c.routes(), t.routes(), i.routes(), sec.routes(), pr.routes(), oc.routes(), pa.routes(), pk.routes())}
}

var notFound = map[string]errcode.Code{
	"tender_id": errcode.TenderNotFound, "item_id": errcode.ComplianceItemNotFound, "package_id": errcode.PackageNotFound,
	"invitation_id": errcode.InvitationNotFound, "security_id": errcode.SecurityNotFound,
	"handoff_id": errcode.PricingHandoffNotFound, "partner_id": errcode.PartnerNotFound,
}

// pathIDs reads the named path parameters; a malformed one answers its not-found code.
func pathIDs(c *gin.Context, names ...string) ([]uuid.UUID, bool) {
	return pathIDsAs(c, notFound, names...)
}

func pathIDsAs(c *gin.Context, codes map[string]errcode.Code, names ...string) ([]uuid.UUID, bool) {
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
