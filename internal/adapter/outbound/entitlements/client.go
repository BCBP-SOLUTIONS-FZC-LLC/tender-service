// Package entitlements reads a tenant's entitlements and caches them (LLD §11.5, §16.9).
package entitlements

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// LLD §11.5.
const (
	fresh      = 60 * time.Second
	renewal    = 120 * time.Second
	lastGood   = 10 * time.Minute
	lockTTL    = 5 * time.Second
	keyPrefix  = "tnd:ent:"
	lockPrefix = "tnd:entlock:"
)

type Client struct {
	peer    *peer.Client
	cache   port.Cache
	timeout time.Duration
	now     func() time.Time
	jitter  func() float64
	metrics port.Metrics
}

var _ port.EntitlementSource = (*Client)(nil)

func New(p *peer.Client, cache port.Cache, timeout time.Duration) *Client {
	return &Client{peer: p, cache: cache, timeout: timeout, now: time.Now, jitter: rand.Float64, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the client counts its cache requests (§11.1 rule 8).
func (c *Client) WithMetrics(m port.Metrics) *Client {
	c.metrics = m
	return c
}

type answer struct {
	Version      string   `json:"version"`
	Plan         string   `json:"plan"`
	State        string   `json:"state"`
	FeatureFlags []string `json:"feature_flags"`
	Limits       struct {
		ConcurrentTenderLimit struct {
			Value *int `json:"value"`
		} `json:"concurrent_tender_limit"`
	} `json:"limits"`
}

type cached struct {
	Answer    answer    `json:"answer"`
	FetchedAt time.Time `json:"fetched_at"`
}

func (a answer) entitlements() port.Entitlements {
	return port.Entitlements{
		Version: a.Version, Plan: a.Plan, State: a.State, FeatureFlags: a.FeatureFlags,
		ConcurrentTenderLimit: a.Limits.ConcurrentTenderLimit.Value,
	}
}

// Get serves a cached answer younger than a minute, jittered by ten percent. Up to two minutes it serves
// the held answer while one background read under the lock renews it; after that it reads again. A failed
// read serves the last good answer for ten minutes after it was fetched.
func (c *Client) Get(ctx context.Context, tenantID uuid.UUID) (port.Entitlements, error) {
	key := Key(tenantID)
	var held *cached
	raw, result := port.Lookup(ctx, c.cache, key)
	if result == port.CacheHit {
		var h cached
		if json.Unmarshal(raw, &h) == nil {
			held = &h
		} else {
			result = port.CacheMiss
		}
	}
	now := c.now()
	freshFor := time.Duration(float64(fresh) * (0.9 + 0.2*c.jitter()))
	switch {
	case held == nil:
	case now.Sub(held.FetchedAt) < freshFor:
		c.metrics.CacheRequest(port.CacheEntitlements, port.CacheHit)
		return held.Answer.entitlements(), nil
	case now.Sub(held.FetchedAt) < renewal:
		c.metrics.CacheRequest(port.CacheEntitlements, port.CacheStale)
		if c.cache.Lock(ctx, lockPrefix+tenantID.String(), lockTTL) {
			go func() { _, _ = c.read(context.WithoutCancel(ctx), tenantID, key, now) }()
		}
		return held.Answer.entitlements(), nil
	}
	if held != nil {
		result = port.CacheMiss
	}
	a, err := c.read(ctx, tenantID, key, now)
	if err == nil {
		c.metrics.CacheRequest(port.CacheEntitlements, result)
		return a.entitlements(), nil
	}
	if errors.Is(err, peer.ErrUnavailable) && held != nil && now.Sub(held.FetchedAt) < lastGood {
		c.metrics.CacheRequest(port.CacheEntitlements, port.CacheStale)
		return held.Answer.entitlements(), nil
	}
	c.metrics.CacheRequest(port.CacheEntitlements, result)
	// A 404 is a tenant unknown to the platform, which a retry never changes (§16.9).
	var se *peer.StatusError
	if errors.As(err, &se) {
		if se.Status == http.StatusNotFound {
			return port.Entitlements{}, errcode.Wrap(errcode.TenantNotFound, "", err)
		}
		return port.Entitlements{}, c.peer.Unmapped(se)
	}
	return port.Entitlements{}, errcode.Wrap(errcode.EntitlementsUnavailable, "", err)
}

// read asks the Entitlements service and caches a good answer.
func (c *Client) read(ctx context.Context, tenantID uuid.UUID, key string, now time.Time) (answer, error) {
	var a answer
	err := c.peer.Do(ctx, peer.Call{
		Operation: "entitlements", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/entitlements",
		Tenant: tenantID, Caller: peer.System, Timeout: c.timeout, Retries: 1, Response: &a,
	})
	if err != nil {
		return a, err
	}
	raw, _ := json.Marshal(cached{Answer: a, FetchedAt: now})
	c.cache.Set(ctx, key, raw, lastGood)
	return a, nil
}

func (c *Client) Invalidate(ctx context.Context, tenantID uuid.UUID) {
	c.cache.Delete(ctx, Key(tenantID))
}

// Key is the cache key of a tenant's answer, tnd:ent:{tenant} (§11.5).
func Key(tenantID uuid.UUID) string { return keyPrefix + tenantID.String() }
