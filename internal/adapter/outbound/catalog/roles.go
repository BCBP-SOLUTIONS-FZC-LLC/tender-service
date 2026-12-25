package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
	now     func() time.Time
}

var _ port.TenantRoles = (*Roles)(nil)

// NewRoles builds the read.
func NewRoles(p *peer.Client, cache port.Cache, timeout time.Duration) *Roles {
	return &Roles{peer: p, cache: cache, timeout: timeout, now: time.Now}
}

// The version in the key keeps an entry of an earlier shape from being read as this one.
func rolesKey(tenant uuid.UUID) string { return "tnd:roles:v2:" + tenant.String() }

type rolesEntry struct {
	Roles     map[string]port.TenantRole `json:"roles"`
	FetchedAt time.Time                  `json:"fetched_at"`
}

// Roles answers the tenant's roles by name, which is the role code, from the cache inside 600 s. An outage answers
// DEPARTMENTS_UNAVAILABLE and any other refusal INTERNAL_ERROR (§16.7 rule 8). The cache family is not counted: §11.1
// rule 8 names none for it.
func (r *Roles) Roles(ctx context.Context, tenantID uuid.UUID) (map[string]port.TenantRole, error) {
	now := r.now()
	if raw, result := port.Lookup(ctx, r.cache, rolesKey(tenantID)); result == port.CacheHit {
		var e rolesEntry
		if json.Unmarshal(raw, &e) == nil && now.Sub(e.FetchedAt) < RolesFresh {
			return e.Roles, nil
		}
	}
	var resp struct {
		Roles []struct {
			ID           uuid.UUID `json:"id"`
			Name         string    `json:"name"`
			IsActive     bool      `json:"is_active"`
			IsAssignable bool      `json:"is_assignable"`
		} `json:"roles"`
	}
	err := r.peer.Do(ctx, peer.Call{
		Operation: "roles", Method: http.MethodGet, Path: "/api/v1/internal/roles?tenant_id=" + tenantID.String(), Tenant: tenantID, Caller: peer.System,
		Timeout: r.timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		var se *peer.StatusError
		if errors.As(err, &se) {
			return nil, r.peer.Unmapped(se)
		}
		return nil, errcode.Wrap(errcode.DepartmentsUnavailable, "", err)
	}
	roles := make(map[string]port.TenantRole, len(resp.Roles))
	for _, it := range resp.Roles {
		if held, ok := roles[it.Name]; ok && held.Active && held.Assignable {
			continue
		}
		roles[it.Name] = port.TenantRole{ID: it.ID, Active: it.IsActive, Assignable: it.IsAssignable}
	}
	raw, _ := json.Marshal(rolesEntry{Roles: roles, FetchedAt: now})
	r.cache.Set(ctx, rolesKey(tenantID), raw, RolesFresh)
	return roles, nil
}
