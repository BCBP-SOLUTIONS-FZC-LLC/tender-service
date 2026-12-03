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
)

// Identity headers of LLD §5.1.1.
const (
	headerTenantID      = "x-tenant-id"
	headerUserID        = "x-user-id"
	headerDepartments   = "x-departments"
	headerTenantRoles   = "x-tenant-roles"
	headerPlan          = "x-plan"
	headerFeatureFlags  = "x-feature-flags"
	headerResidency     = "x-residency-mode"
	headerAuthTime      = "x-auth-time"
	headerCorrelationID = "x-correlation-id"
	// headerClientCert carries the caller's mesh identity (TS-Q17).
	headerClientCert = "x-forwarded-client-cert"
)

// Header bounds of §12.10.
const (
	maxRoles           = 64
	maxRolesBytes      = 4096
	maxDepartments     = 200
	maxDepartmentBytes = 16 << 10
)

// UserIdentity reads the gateway's identity headers of a user route (§12.4
// step 1). A missing, repeated or non-UUID tenant or user, or a role or
// department header over its bound, answers 401 IDENTITY_MISSING (§12.10). A
// write on a read-only tenant answers 403 TENANT_READ_ONLY (§5.1.1).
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

// SystemIdentity reads the headers of an internal route (§12.9). The caller's
// mesh principal must be one of admitted, x-user-id must be iam-system, and
// x-tenant-roles must hold iam-system.
func SystemIdentity(admitted ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		tenant, err := single(c, headerTenantID)
		users := c.Request.Header.Values(headerUserID)
		if err != nil || len(users) != 1 || users[0] != identity.SystemUser || !withinBounds(c) {
			AbortWithError(c, errcode.New(errcode.IdentityMissing, ""))
			return
		}
		if !callerAdmitted(c.GetHeader(headerClientCert), admitted) {
			AbortWithError(c, errcode.New(errcode.CallerNotAdmitted, ""))
			return
		}
		id := readIdentity(c, tenant)
		if !id.HasRole(identity.SystemUser) {
			AbortWithError(c, errcode.New(errcode.RoleInsufficient, ""))
			return
		}
		id.System = true
		attach(c, id)
	}
}

// PathTenant refuses an internal request whose x-tenant-id differs from the
// tenant in the path (§12.9 rule 4).
func PathTenant(param string) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := identity.From(c.Request.Context())
		path, err := uuid.Parse(c.Param(param))
		if !ok || err != nil || path != id.TenantID {
			AbortWithError(c, errcode.New(errcode.TenantPathMismatch, "").With("security_event", "tenancy_violation"))
			return
		}
		c.Next()
	}
}

// FreshAuthentication refuses a call whose x-auth-time is missing, older than
// maxAge or more than 60 s ahead (§12.8 rules 4 and 5).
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

// single returns the header's one value as a UUID.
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

// attach puts the identity and the tenant setting on the request context, so
// every pooled connection sets app.tenant_id from it (§3.2, §17.1.2).
func attach(c *gin.Context, id identity.Identity) {
	ctx := identity.With(c.Request.Context(), id)
	ctx = pgcommon.WithGUCSet(ctx, pgdomain.GUCSet{TenantID: id.TenantID.String()})
	c.Request = c.Request.WithContext(ctx)
	c.Next()
}

// callerAdmitted compares the URI of the last element of the forwarded client
// certificate, the immediate caller, with the admitted principals.
func callerAdmitted(xfcc string, admitted []string) bool {
	if xfcc == "" {
		return false
	}
	elements := strings.Split(xfcc, ",")
	for _, field := range strings.Split(elements[len(elements)-1], ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok || !strings.EqualFold(key, "URI") {
			continue
		}
		principal := strings.TrimPrefix(strings.Trim(value, `"`), "spiffe://")
		return principal != "" && slices.Contains(admitted, principal)
	}
	return false
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}
