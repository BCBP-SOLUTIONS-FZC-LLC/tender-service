// Package catalog resolves the IAM Catalog's system departments (LLD §7.1.0,
// §11.11, §16.7).
package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Cache windows of §11.11.
const (
	Fresh = 600 * time.Second
	Stale = 24 * time.Hour
)

// Departments implements port.SystemDepartments: read through the cache key
// tnd:sysdept:{tenant}, fresh for 600 s, then served stale for 24 hours while
// the Catalog read fails.
type Departments struct {
	peer    *peer.Client
	cache   port.Cache
	timeout time.Duration
	now     func() time.Time
}

// NewDepartments returns the resolver. timeout is CATALOG_TIMEOUT.
func NewDepartments(p *peer.Client, cache port.Cache, timeout time.Duration) *Departments {
	return &Departments{peer: p, cache: cache, timeout: timeout, now: time.Now}
}

type entry struct {
	IDs       access.SystemDepartments `json:"ids"`
	FetchedAt time.Time                `json:"fetched_at"`
}

func key(tenant uuid.UUID) string { return "tnd:sysdept:" + tenant.String() }

// Resolve returns the system department ids of the tenant's environment.
func (d *Departments) Resolve(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error) {
	var cached *entry
	if raw, ok := d.cache.Get(ctx, key(tenantID)); ok {
		var e entry
		if json.Unmarshal(raw, &e) == nil {
			cached = &e
		}
	}
	now := d.now()
	if cached != nil && now.Sub(cached.FetchedAt) < Fresh {
		return cached.IDs, nil
	}
	ids, err := d.fetch(ctx, tenantID)
	if err == nil {
		raw, _ := json.Marshal(entry{IDs: ids, FetchedAt: now})
		d.cache.Set(ctx, key(tenantID), raw, Fresh+Stale)
		return ids, nil
	}
	if cached != nil && now.Sub(cached.FetchedAt) < Fresh+Stale {
		return cached.IDs, nil
	}
	return access.SystemDepartments{}, errcode.Wrap(errcode.DepartmentsUnavailable, "", err)
}

func (d *Departments) fetch(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error) {
	var resp struct {
		Items []struct {
			ID   uuid.UUID `json:"id"`
			Code string    `json:"code"`
		} `json:"items"`
	}
	err := d.peer.Do(ctx, peer.Call{
		Method: http.MethodGet, Path: "/api/v1/departments", Tenant: tenantID, Caller: peer.System,
		Timeout: d.timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		return access.SystemDepartments{}, err
	}
	var ids access.SystemDepartments
	for _, it := range resp.Items {
		switch it.Code {
		case access.CodeTenderBD:
			ids.TenderBD = it.ID
		case access.CodeProcurement:
			ids.Procurement = it.ID
		case access.CodeContracts:
			ids.Contracts = it.ID
		}
	}
	return ids, nil
}
