package http

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestJoinPutsModuleRoutesTogether(t *testing.T) {
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	user := func(path string) Route {
		return Route{Method: http.MethodGet, Path: path, Phase: 1, Handlers: []gin.HandlerFunc{ok}}
	}
	first := Routes{User: []Route{user("/tenders")}, Internal: []Route{user("/tenants/:tenant_id/tenders/:tender_id")}}
	second := Routes{User: []Route{user("/tender-settings")}}

	joined := Join(first, second, Routes{})
	assert.Equal(t, []string{"/tenders", "/tender-settings"}, paths(joined.User), "user routes keep the order of the lists")
	assert.Equal(t, []string{"/tenants/:tenant_id/tenders/:tender_id"}, paths(joined.Internal))
	assert.Empty(t, Join().User)

	plus := second.Plus([]Route{user("/approval-limits")})
	assert.Equal(t, []string{"/tender-settings", "/approval-limits"}, paths(plus.User))
}

func TestSpecOperationNamesTheOpenAPIOperation(t *testing.T) {
	r := Route{Method: http.MethodGet, Path: "/tenders/:tender_id/stages/:stage_id"}
	assert.Equal(t, "GET /api/v1/tenders/{tender_id}/stages/{stage_id}", SpecOperation(UserPrefix, r))
	batch := Route{Method: http.MethodPost, Path: `/tenders\:batch`}
	assert.Equal(t, "POST /api/v1/tenders:batch", SpecOperation(UserPrefix, batch), "an escaped colon is a custom method of the spec")
	internal := Route{Method: http.MethodPost, Path: "/tenants/:tenant_id/tenders/:tender_id/exists"}
	assert.Equal(t, "POST /api/v1/internal/tenants/{tenant_id}/tenders/{tender_id}/exists", SpecOperation(InternalPrefix, internal))
}

func TestRouteSystemUserDefaultsToIAMSystem(t *testing.T) {
	assert.Equal(t, "iam-system", Route{}.SystemUser())
	assert.Equal(t, "notification-system", Route{System: "notification-system"}.SystemUser())
}

func paths(rs []Route) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Path
	}
	return out
}
