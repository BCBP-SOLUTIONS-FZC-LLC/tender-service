package http

import (
	"fmt"
	"regexp"

	"github.com/gin-gonic/gin"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
)

// Route is one operation of api/openapi.yaml and its handler chain. Path uses
// Gin's :param syntax.
type Route struct {
	Method   string
	Path     string
	Handlers []gin.HandlerFunc
}

var ginParam = regexp.MustCompile(`/:([A-Za-z_]+)`)

// specOp is the operation key of a Gin route in OpenAPI syntax.
func specOp(method, ginPath string) string {
	return method + " " + ginParam.ReplaceAllString(ginPath, "/{$1}")
}

// phaseIndex maps each OpenAPI operation to its phase entry.
func phaseIndex() (map[string]apispec.Operation, error) {
	ops, err := apispec.Phases()
	if err != nil {
		return nil, err
	}
	idx := make(map[string]apispec.Operation, len(ops))
	for _, op := range ops {
		if _, dup := idx[op.Op]; dup {
			return nil, fmt.Errorf("api/phases.yaml lists %s twice", op.Op)
		}
		idx[op.Op] = op
	}
	return idx, nil
}

// register adds each route of a deployed phase to g. A route absent from the
// OpenAPI file is a programming error; a route of a later phase is left out
// of the build (LLD §1.3).
func register(g gin.IRoutes, idx map[string]apispec.Operation, deployed int, routes []Route) error {
	for _, r := range routes {
		op, ok := idx[specOp(r.Method, groupPath(g, r.Path))]
		if !ok {
			return fmt.Errorf("route %s %s is not an operation of api/openapi.yaml", r.Method, groupPath(g, r.Path))
		}
		if op.Phase > deployed {
			continue
		}
		g.Handle(r.Method, r.Path, r.Handlers...)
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
