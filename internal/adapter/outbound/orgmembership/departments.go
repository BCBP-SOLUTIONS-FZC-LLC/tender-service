// Package orgmembership reads the tenant's department list from Org & Membership (LLD §16.4).
package orgmembership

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

// LLD §11.6. namesStale is the age from the fetch up to which the last good map serves after a failed read.
const (
	namesFresh = 60 * time.Second
	namesStale = 10 * time.Minute
)

type Departments struct {
	peer    *peer.Client
	cache   port.Cache
	timeout time.Duration
	now     func() time.Time
	metrics port.Metrics
}

func NewDepartments(p *peer.Client, cache port.Cache, timeout time.Duration) *Departments {
	return &Departments{peer: p, cache: cache, timeout: timeout, now: time.Now, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the client counts its cache requests (§11.1 rule 8).
func (d *Departments) WithMetrics(m port.Metrics) *Departments {
	d.metrics = m
	return d
}

type names struct {
	Names     map[uuid.UUID]string `json:"names"`
	FetchedAt time.Time            `json:"fetched_at"`
}

func key(tenant uuid.UUID) string { return "tnd:dept:" + tenant.String() }

// Active reads the active departments fresh, for the share check (§7.1.28 step 2).
func (d *Departments) Active(ctx context.Context, tenantID uuid.UUID) (map[uuid.UUID]string, error) {
	out, err := d.fetch(ctx, tenantID)
	if err != nil {
		return nil, d.failure(err)
	}
	return out, nil
}

// failure answers a failed read. A refusal is no outage: no mapping of §16.4 covers it, so it answers 500
// INTERNAL_ERROR and is counted.
func (d *Departments) failure(err error) error {
	var se *peer.StatusError
	if errors.As(err, &se) {
		return d.peer.Unmapped(se)
	}
	return errcode.Wrap(errcode.DepartmentsUnavailable, "", err)
}

// Names serves the cached names. After a failed read the last good map serves
// for at most 10 minutes, then the names are unknown.
func (d *Departments) Names(ctx context.Context, tenantID uuid.UUID) map[uuid.UUID]string {
	var cached *names
	raw, result := port.Lookup(ctx, d.cache, key(tenantID))
	if result == port.CacheHit {
		var n names
		if json.Unmarshal(raw, &n) == nil {
			cached = &n
		}
		result = port.CacheMiss
	}
	now := d.now()
	if cached != nil && now.Sub(cached.FetchedAt) < namesFresh {
		d.metrics.CacheRequest(port.CacheDepartments, port.CacheHit)
		return cached.Names
	}
	fresh, err := d.fetch(ctx, tenantID)
	if err == nil {
		d.metrics.CacheRequest(port.CacheDepartments, result)
		raw, _ := json.Marshal(names{Names: fresh, FetchedAt: now})
		d.cache.Set(ctx, key(tenantID), raw, namesStale)
		return fresh
	}
	_ = d.failure(err)
	if cached != nil && now.Sub(cached.FetchedAt) < namesStale {
		d.metrics.CacheRequest(port.CacheDepartments, port.CacheStale)
		return cached.Names
	}
	d.metrics.CacheRequest(port.CacheDepartments, result)
	return map[uuid.UUID]string{}
}

func (d *Departments) fetch(ctx context.Context, tenantID uuid.UUID) (map[uuid.UUID]string, error) {
	var resp struct {
		Items []struct {
			DepartmentID uuid.UUID `json:"department_id"`
			Name         string    `json:"name"`
			IsActive     bool      `json:"is_active"`
		} `json:"items"`
	}
	err := d.peer.Do(ctx, peer.Call{
		Operation: "departments", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/departments", Tenant: tenantID,
		Caller: peer.System, Timeout: d.timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(resp.Items))
	for _, it := range resp.Items {
		if it.IsActive {
			out[it.DepartmentID] = it.Name
		}
	}
	return out, nil
}
