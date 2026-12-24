package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// RolesFresh is how long the tenant's roles serve from the cache (LLD §16.7).
const RolesFresh = 600 * time.Second

// Roles is the Catalog roles read (LLD §16.7).
type Roles struct {
	peer    *peer.Client
	cache   port.Cache
	timeout time.Duration
	log     port.Logger
	now     func() time.Time
	// unserved guards the one warning of an unserved read.
	unserved sync.Once
}

var _ port.TenantRoles = (*Roles)(nil)

// NewRoles builds the read; log, when set, takes the one warning of an unserved read.
func NewRoles(p *peer.Client, cache port.Cache, timeout time.Duration, log port.Logger) *Roles {
	return &Roles{peer: p, cache: cache, timeout: timeout, log: log, now: time.Now}
}

func rolesKey(tenant uuid.UUID) string { return "tnd:roles:" + tenant.String() }

type rolesEntry struct {
	Roles     map[string]uuid.UUID `json:"roles"`
	FetchedAt time.Time            `json:"fetched_at"`
}

// Roles answers the tenant's roles by code, from the cache inside 600 s. A 404 or 501 means the Catalog does not serve the
// read yet: no roles, not served, and one warning per process; an outage answers DEPARTMENTS_UNAVAILABLE and any other
// refusal INTERNAL_ERROR (§16.7 rule 8). The cache family is not counted: §11.1 rule 8 names none for it.
func (r *Roles) Roles(ctx context.Context, tenantID uuid.UUID) (map[string]uuid.UUID, bool, error) {
	now := r.now()
	if raw, result := port.Lookup(ctx, r.cache, rolesKey(tenantID)); result == port.CacheHit {
		var e rolesEntry
		if json.Unmarshal(raw, &e) == nil && now.Sub(e.FetchedAt) < RolesFresh {
			return e.Roles, true, nil
		}
	}
	var resp struct {
		Items []struct {
			RoleID uuid.UUID `json:"role_id"`
			Code   string    `json:"code"`
		} `json:"items"`
	}
	err := r.peer.Do(ctx, peer.Call{
		Operation: "roles", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/roles", Tenant: tenantID, Caller: peer.System,
		Timeout: r.timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		return r.failure(err)
	}
	roles := make(map[string]uuid.UUID, len(resp.Items))
	for _, it := range resp.Items {
		roles[it.Code] = it.RoleID
	}
	raw, _ := json.Marshal(rolesEntry{Roles: roles, FetchedAt: now})
	r.cache.Set(ctx, rolesKey(tenantID), raw, RolesFresh)
	return roles, true, nil
}

func (r *Roles) failure(err error) (map[string]uuid.UUID, bool, error) {
	var se *peer.StatusError
	var ue *peer.UnavailableError
	switch {
	case errors.As(err, &se) && se.Status == http.StatusNotFound, errors.As(err, &ue) && ue.Status == http.StatusNotImplemented:
		r.unserved.Do(func() {
			if r.log != nil {
				r.log.Warn("the Catalog roles read is not served; limit roles are accepted on their form and no role holder is told",
					map[string]any{"peer": "catalog"})
			}
		})
		return nil, false, nil
	case errors.As(err, &se):
		return nil, false, r.peer.Unmapped(se)
	default:
		return nil, false, errcode.Wrap(errcode.DepartmentsUnavailable, "", err)
	}
}
