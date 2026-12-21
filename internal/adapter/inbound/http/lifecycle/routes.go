// Package lifecycle holds the HTTP handlers of the Lifecycle module (LLD §5.2.1).
package lifecycle

import (
	"slices"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type Services struct {
	Tenders       *svclc.Tenders
	Assignment    *svclc.Assignment
	Bindings      *svclc.Bindings
	Failures      *svclc.Failures
	Sharing       *svclc.Sharing
	Grants        *svclc.Grants
	Restriction   *svclc.Restriction
	Internal      *svclc.Internal
	Reporting     *svclc.Reporting
	Register      *svclc.Register
	Dashboard     *svclc.Dashboard
	Steps         *svclc.Steps
	Privacy       *svclc.Privacy
	Exports       *svclc.SubjectExports
	TenantExports *svclc.TenantExports
	Reject        RejectFunc
	Callers       Callers
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	t := &tenderHandlers{Tenders: s.Tenders, Assignment: s.Assignment}
	b := &bindingHandlers{Bindings: s.Bindings}
	f := &failureHandlers{Failures: s.Failures}
	d := &departmentHandlers{Sharing: s.Sharing}
	g := &grantHandlers{Grants: s.Grants}
	r := &restrictionHandlers{Restriction: s.Restriction}
	i := &internalHandlers{Internal: s.Internal, Reporting: s.Reporting, Register: s.Register}
	db := &dashboardHandlers{Dashboard: s.Dashboard}
	st := &stepHandlers{Steps: s.Steps}
	rj := &rejectionHandlers{tenders: s.Tenders, reject: s.Reject}
	pv := &privacyHandlers{Privacy: s.Privacy, Exports: s.Exports}
	te := &tenantExportHandlers{Exports: s.TenantExports}
	return web.Routes{
		User: slices.Concat(db.routes(), t.routes(), t.moveRoutes(), t.stageRoutes(), st.routes(), rj.routes(), b.routes(), f.routes(), d.routes(), g.routes(),
			r.routes(), pv.routes(), te.userRoutes()),
		Internal: slices.Concat(i.routes(s.Callers), te.internalRoutes(s.Callers)),
		Public:   te.publicRoutes(),
	}
}

func cursor(c *web.Cursor) *lifecycle.Cursor {
	if c == nil {
		return nil
	}
	return &lifecycle.Cursor{At: c.At, ID: c.ID}
}

func nextCursor(c *lifecycle.Cursor) *string {
	if c == nil {
		return nil
	}
	s := web.EncodeCursor(c.At, c.ID)
	return &s
}
