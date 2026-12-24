package http

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

type Route struct {
	Method    string
	Path      string
	Handlers  []gin.HandlerFunc
	Phase     int
	FreshAuth bool
	// Sealing runs a user route under the sealing deadline, so the request ends no later than its key lease (§10.3 rule 5).
	Sealing bool
	Callers []string
	// System is the system user an internal route admits; empty admits iam-system.
	System string
	// CrossTenant marks an internal route that belongs to no tenant: it has no tenant in its path and reads no
	// x-tenant-id (§5.2.1.12.8).
	CrossTenant bool
}

// SystemUser is the system user an internal route admits (§12.9).
func (r Route) SystemUser() string {
	if r.System == "" {
		return identity.SystemUser
	}
	return r.System
}

type chainFunc func(Route) []gin.HandlerFunc

var ginParam = regexp.MustCompile(`/:([A-Za-z_]+)`)

// specOp maps a gin path to its OpenAPI operation. A custom method such as
// tenders:batch is written with an escaped colon in gin: `tenders\:batch`.
func specOp(method, ginPath string) string {
	return method + " " + strings.ReplaceAll(ginParam.ReplaceAllString(ginPath, "/{$1}"), `\:`, ":")
}

func register(g gin.IRoutes, ops map[string]bool, deployed int, routes []Route, chain chainFunc) error {
	for _, r := range routes {
		op := specOp(r.Method, groupPath(g, r.Path))
		if !ops[op] {
			return fmt.Errorf("route %s is not an operation of api/openapi.yaml", op)
		}
		if r.Phase < 1 {
			return fmt.Errorf("route %s names no release phase", op)
		}
		if r.Phase > deployed {
			continue
		}
		g.Handle(r.Method, r.Path, chain(r)...)
	}
	return nil
}

func groupPath(g gin.IRoutes, rel string) string {
	if rg, ok := g.(*gin.RouterGroup); ok {
		return joinPath(rg.BasePath(), rel)
	}
	return rel
}

func joinPath(base, rel string) string {
	switch {
	case rel == "":
		return base
	case base == "" || base == "/":
		return rel
	case base[len(base)-1] == '/' && rel[0] == '/':
		return base + rel[1:]
	default:
		return base + rel
	}
}

// Plus adds user routes to a list.
func (r Routes) Plus(user []Route) Routes {
	r.User = append(r.User, user...)
	return r
}

// Join puts several modules' route lists together.
func Join(lists ...Routes) Routes {
	var out Routes
	for _, l := range lists {
		out.User = append(out.User, l.User...)
		out.Internal = append(out.Internal, l.Internal...)
		out.Public = append(out.Public, l.Public...)
	}
	return out
}

// SpecOperation is the OpenAPI operation of a route under a prefix, as "GET /api/v1/tenders/{tender_id}".
func SpecOperation(prefix string, r Route) string {
	return specOp(r.Method, joinPath(prefix, r.Path))
}
