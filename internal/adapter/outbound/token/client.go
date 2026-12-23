// Package token reads a tenant's automation principal from the Token Service (LLD §16.6, §11.9).
package token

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
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

const (
	// fixedUser is the user id the Token Service admits on its internal read (§16.6).
	fixedUser = "00000000-0000-0000-0000-0000000000a1"
	fresh     = 5 * time.Minute
	stale     = time.Hour
	revoked   = "revoked"
)

type Client struct {
	peer    *peer.Client
	cache   port.Cache
	timeout time.Duration
	now     func() time.Time
	metrics port.Metrics
}

var _ portauth.Principals = (*Client)(nil)

func New(p *peer.Client, cache port.Cache, timeout time.Duration) *Client {
	return &Client{peer: p, cache: cache, timeout: timeout, now: time.Now, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the client counts its cache requests (§11.1 rule 8).
func (c *Client) WithMetrics(m port.Metrics) *Client {
	c.metrics = m
	return c
}

// Key is the cache key of a tenant's principal, which ServiceAccountRegistered deletes.
func Key(tenantID uuid.UUID) string { return "tnd:principal:" + tenantID.String() }

type cached struct {
	PrincipalID   uuid.UUID `json:"principal_id"`
	PrincipalSub  string    `json:"principal_sub"`
	Status        string    `json:"status"`
	RecordVersion int64     `json:"record_version"`
	FetchedAt     time.Time `json:"fetched_at"`
}

// Principal answers a fresh cached principal, else reads it. A failed read serves the last good answer for at most
// an hour. A missing or revoked principal is never cached.
func (c *Client) Principal(ctx context.Context, tenantID uuid.UUID) (portauth.Principal, error) {
	var last *cached
	raw, result := port.Lookup(ctx, c.cache, Key(tenantID))
	if result == port.CacheHit {
		var v cached
		if json.Unmarshal(raw, &v) == nil {
			if c.now().Sub(v.FetchedAt) < fresh {
				c.metrics.CacheRequest(port.CachePrincipal, port.CacheHit)
				return portauth.Principal{ID: v.PrincipalID, Status: v.Status}, nil
			}
			last = &v
		}
		result = port.CacheMiss
	}
	var got cached
	h := http.Header{}
	h.Set("x-user-id", fixedUser)
	h.Set("x-tenant-id", tenantID.String())
	err := c.peer.Do(ctx, peer.Call{
		Operation: "service_account", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/service-accounts/platform-automation",
		Tenant: tenantID, Caller: peer.Workload, Timeout: c.timeout, Retries: 1, Header: h, Response: &got,
	})
	var se *peer.StatusError
	if err != nil && !errors.As(err, &se) && last != nil && c.now().Sub(last.FetchedAt) < stale {
		result = port.CacheStale
	}
	c.metrics.CacheRequest(port.CachePrincipal, result)
	switch {
	case errors.As(err, &se) && se.Status == http.StatusNotFound:
		c.cache.Delete(ctx, Key(tenantID))
		return portauth.Principal{}, errcode.New(errcode.AutomationPrincipalRevoked, "")
	case errors.As(err, &se) && se.Code == "TENANT_PATH_MISMATCH":
		return portauth.Principal{}, errcode.Wrap(errcode.InternalError, "", err)
	case errors.As(err, &se):
		return portauth.Principal{}, c.peer.Unmapped(se)
	case err != nil:
		if last != nil && c.now().Sub(last.FetchedAt) < stale {
			return portauth.Principal{ID: last.PrincipalID, Status: last.Status}, nil
		}
		return portauth.Principal{}, errcode.Wrap(errcode.AutomationPrincipalUnavailable, "", err)
	}
	if got.Status == revoked {
		c.cache.Delete(ctx, Key(tenantID))
		return portauth.Principal{}, errcode.New(errcode.AutomationPrincipalRevoked, "")
	}
	got.FetchedAt = c.now()
	if raw, err := json.Marshal(got); err == nil {
		c.cache.Set(ctx, Key(tenantID), raw, stale)
	}
	return portauth.Principal{ID: got.PrincipalID, Status: got.Status}, nil
}
