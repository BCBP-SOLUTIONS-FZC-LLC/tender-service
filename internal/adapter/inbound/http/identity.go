package http

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	pgdomain "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	headerTenantID      = gincommon.HeaderTenantID
	headerUserID        = gincommon.HeaderUserID
	headerDepartments   = "x-departments"
	headerTenantRoles   = gincommon.HeaderTenantRoles
	headerPlan          = "x-plan"
	headerFeatureFlags  = "x-feature-flags"
	headerResidency     = "x-residency-mode"
	headerAuthTime      = "x-auth-time"
	headerCorrelationID = "x-correlation-id"
	headerClientCert    = "x-forwarded-client-cert"
)

const (
	maxRoles           = 64
	maxRolesBytes      = 4096
	maxDepartments     = 200
	maxDepartmentBytes = 16 << 10
)

func UserIdentity() gin.HandlerFunc {
	return func(c *gin.Context) {
		tenant, errT := single(c, headerTenantID)
		user, errU := single(c, headerUserID)
		if errT != nil || errU != nil || !withinBounds(c) {
			AbortWithError(c, errcode.New(errcode.IdentityMissing, ""))
			return
		}
		id := readIdentity(c, tenant)
		id.UserID = user
		if id.ReadOnly() && !safeMethod(c.Request.Method) {
			AbortWithError(c, errcode.New(errcode.TenantReadOnly, ""))
			return
		}
		attach(c, id)
	}
}

// SystemIdentity admits a mesh caller that sends the given system user as x-user-id and in x-tenant-roles.
func SystemIdentity(system string, admitted ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		tenant, err := single(c, headerTenantID)
		if err != nil {
			AbortWithError(c, errcode.New(errcode.IdentityMissing, ""))
			return
		}
		if id, ok := systemCaller(c, tenant, system, admitted); ok {
			attach(c, id)
		}
	}
}

// CrossTenantSystemIdentity admits a system caller on a route that belongs to no tenant: x-tenant-id is neither required
// nor read, and no tenant setting reaches the database (§5.2.1.12.8).
func CrossTenantSystemIdentity(system string, admitted ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if id, ok := systemCaller(c, uuid.Nil, system, admitted); ok {
			c.Request = c.Request.WithContext(identity.With(c.Request.Context(), id))
			c.Next()
		}
	}
}

// systemCaller checks the system user, the mesh principal and the system role of §12.9, aborting the request on a
// refusal.
func systemCaller(c *gin.Context, tenant uuid.UUID, system string, admitted []string) (identity.Identity, bool) {
	users := c.Request.Header.Values(headerUserID)
	if len(users) != 1 || users[0] != system || !withinBounds(c) {
		AbortWithError(c, errcode.New(errcode.IdentityMissing, ""))
		return identity.Identity{}, false
	}
	if !callerAdmitted(c.GetHeader(headerClientCert), admitted) {
		AbortWithError(c, errcode.New(errcode.CallerNotAdmitted, ""))
		return identity.Identity{}, false
	}
	id := readIdentity(c, tenant)
	if !id.HasRole(system) {
		AbortWithError(c, errcode.New(errcode.RoleInsufficient, ""))
		return identity.Identity{}, false
	}
	id.System = true
	return id, true
}

// PathTenant refuses a path tenant that differs from x-tenant-id and logs the
// security event, which stays out of the answer (§12.9 rule 4).
func PathTenant(param string, log port.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := identity.From(c.Request.Context())
		path, err := uuid.Parse(c.Param(param))
		if !ok || err != nil || path != id.TenantID {
			if log != nil {
				log.Warn("tenant path mismatch", map[string]any{
					"security_event": "tenancy_violation", "tenant_id": id.TenantID.String(), "path_tenant": c.Param(param),
				})
			}
			AbortWithError(c, errcode.New(errcode.TenantPathMismatch, ""))
			return
		}
		c.Next()
	}
}

func FreshAuthentication(maxAge time.Duration, now func() time.Time) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := identity.From(c.Request.Context())
		if !ok || !id.FreshWithin(now(), maxAge) {
			AbortWithError(c, errcode.New(errcode.FreshAuthenticationRequired, ""))
			return
		}
		c.Next()
	}
}

var errIdentityHeader = errors.New("identity header is not one UUID")

func single(c *gin.Context, name string) (uuid.UUID, error) {
	values := c.Request.Header.Values(name)
	if len(values) != 1 {
		return uuid.Nil, errIdentityHeader
	}
	id, err := uuid.Parse(values[0])
	if err != nil || len(values[0]) != 36 {
		return uuid.Nil, errIdentityHeader
	}
	return id, nil
}

func withinBounds(c *gin.Context) bool {
	roles := c.GetHeader(headerTenantRoles)
	departments := c.GetHeader(headerDepartments)
	return len(roles) <= maxRolesBytes && strings.Count(roles, ",") < maxRoles &&
		len(departments) <= maxDepartmentBytes && strings.Count(departments, ",") < maxDepartments
}

func readIdentity(c *gin.Context, tenant uuid.UUID) identity.Identity {
	return identity.Identity{
		TenantID:      tenant,
		Departments:   identity.ParseDepartments(c.GetHeader(headerDepartments)),
		Roles:         identity.ParseList(c.GetHeader(headerTenantRoles)),
		Plan:          c.GetHeader(headerPlan),
		FeatureFlags:  identity.ParseList(c.GetHeader(headerFeatureFlags)),
		ResidencyMode: c.GetHeader(headerResidency),
		AuthTime:      c.GetHeader(headerAuthTime),
		RequestID:     gincommon.RequestIDFromContext(c),
		CorrelationID: c.GetHeader(headerCorrelationID),
	}
}

func attach(c *gin.Context, id identity.Identity) {
	ctx := identity.With(c.Request.Context(), id)
	ctx = pgcommon.WithGUCSet(ctx, pgdomain.GUCSet{TenantID: id.TenantID.String()})
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

// callerAdmitted reads the URI of the last element of x-forwarded-client-cert,
// the hop nearest the service. Quoted values may hold ',' ';' and '=', so the
// header is split outside quotes only.
func callerAdmitted(xfcc string, admitted []string) bool {
	if xfcc == "" {
		return false
	}
	elements := splitOutsideQuotes(xfcc, ',')
	for _, field := range splitOutsideQuotes(elements[len(elements)-1], ';') {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok || !strings.EqualFold(key, "URI") {
			continue
		}
		principal := strings.TrimPrefix(strings.Trim(value, `"`), "spiffe://")
		return principal != "" && slices.Contains(admitted, principal)
	}
	return false
}

func splitOutsideQuotes(s string, sep rune) []string {
	var out []string
	quoted, escaped, start := false, false, 0
	for i, r := range s {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
		case r == '"':
			quoted = !quoted
		case r == sep && !quoted:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}
