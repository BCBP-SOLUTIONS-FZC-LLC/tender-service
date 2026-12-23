// Package catalog resolves the IAM Catalog's system departments (LLD §7.1.0,
// §11.11, §16.7).
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	Fresh = 600 * time.Second
	Stale = 24 * time.Hour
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

type entry struct {
	IDs       access.SystemDepartments `json:"ids"`
	FetchedAt time.Time                `json:"fetched_at"`
}

func key(tenant uuid.UUID) string { return "tnd:sysdept:" + tenant.String() }

func (d *Departments) Resolve(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error) {
	var cached *entry
	raw, result := port.Lookup(ctx, d.cache, key(tenantID))
	if result == port.CacheHit {
		var e entry
		if json.Unmarshal(raw, &e) == nil {
			cached = &e
		}
		result = port.CacheMiss
	}
	now := d.now()
	if cached != nil && now.Sub(cached.FetchedAt) < Fresh {
		d.metrics.CacheRequest(port.CacheSystemDepartments, port.CacheHit)
		return cached.IDs, nil
	}
	ids, err := d.fetch(ctx, tenantID)
	if err == nil {
		d.metrics.CacheRequest(port.CacheSystemDepartments, result)
		raw, _ := json.Marshal(entry{IDs: ids, FetchedAt: now})
		d.cache.Set(ctx, key(tenantID), raw, Fresh+Stale)
		return ids, nil
	}
	failure := d.failure(err)
	if cached != nil && now.Sub(cached.FetchedAt) < Fresh+Stale {
		d.metrics.CacheRequest(port.CacheSystemDepartments, port.CacheStale)
		return cached.IDs, nil
	}
	d.metrics.CacheRequest(port.CacheSystemDepartments, result)
	return access.SystemDepartments{}, failure
}

// failure answers a failed read. A refusal is no outage: §16.7 maps none, so it answers 500 INTERNAL_ERROR and is
// counted.
func (d *Departments) failure(err error) error {
	var se *peer.StatusError
	if errors.As(err, &se) {
		return d.peer.Unmapped(se)
	}
	return errcode.Wrap(errcode.DepartmentsUnavailable, "", err)
}

func (d *Departments) fetch(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error) {
	var resp struct {
		Departments []struct {
			ID   uuid.UUID `json:"id"`
			Code string    `json:"code"`
		} `json:"departments"`
	}
	err := d.peer.Do(ctx, peer.Call{
		Operation: "departments", Method: http.MethodGet, Path: "/api/v1/internal/departments", Tenant: tenantID, Caller: peer.System,
		Timeout: d.timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		return access.SystemDepartments{}, err
	}
	var ids access.SystemDepartments
	for _, it := range resp.Departments {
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
