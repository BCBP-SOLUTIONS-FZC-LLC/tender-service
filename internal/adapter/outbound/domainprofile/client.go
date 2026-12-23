// Package domainprofile reads the tender Domain Profile from the Domain Profile Service
// and caches it (LLD §11.3, §16.12).
package domainprofile

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// LLD §11.3.
const (
	pinnedTTL = 7 * 24 * time.Hour
	softTTL   = 10 * time.Minute
	hardTTL   = 24 * time.Hour
)

type Client struct {
	peer    *peer.Client
	cache   port.Cache
	timeout time.Duration
	now     func() time.Time
	metrics port.Metrics
}

var _ port.ProfileSource = (*Client)(nil)

func New(p *peer.Client, cache port.Cache, timeout time.Duration) *Client {
	return &Client{peer: p, cache: cache, timeout: timeout, now: time.Now, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the client counts its cache requests (§11.1 rule 8).
func (c *Client) WithMetrics(m port.Metrics) *Client {
	c.metrics = m
	return c
}

type latest struct {
	Version   string          `json:"version"`
	Body      json.RawMessage `json:"body"`
	FetchedAt time.Time       `json:"fetched_at"`
}

func pinnedKey(tenant uuid.UUID, version string) string {
	return "tnd:profile:" + tenant.String() + ":tender:" + version
}

// LatestKey is the cache key of a tenant's latest tender profile (§11.3).
func LatestKey(tenant uuid.UUID) string { return "tnd:profile:" + tenant.String() + ":tender:current" }

// Latest serves the cached latest profile within its soft time to live, asks with
// held_version after it, and serves the cache through a peer outage until the hard time to live.
func (c *Client) Latest(ctx context.Context, tenantID uuid.UUID) (profile.Profile, error) {
	var asked bool
	defer c.timed(time.Now(), &asked)
	key := LatestKey(tenantID)
	var held *latest
	raw, result := port.Lookup(ctx, c.cache, key)
	if result == port.CacheHit {
		var l latest
		if json.Unmarshal(raw, &l) == nil {
			held = &l
		} else {
			result = port.CacheMiss
		}
	}
	now := c.now()
	if held != nil && now.Sub(held.FetchedAt) < softTTL {
		c.metrics.CacheRequest(port.CacheProfile, port.CacheHit)
		return profile.Parse(held.Body)
	}
	query := ""
	if held != nil {
		query = "?held_version=" + url.QueryEscape(held.Version)
		result = port.CacheMiss
	}
	asked = true
	body, err := c.fetch(ctx, tenantID, query)
	if errors.Is(err, peer.ErrUnavailable) && held != nil && now.Sub(held.FetchedAt) < hardTTL {
		result = port.CacheStale
	}
	c.metrics.CacheRequest(port.CacheProfile, result)
	switch {
	case err == nil:
		p, perr := profile.Parse(body)
		if perr != nil {
			return profile.Profile{}, errcode.Wrap(errcode.InternalError, "", perr)
		}
		c.storeLatest(ctx, key, latest{Version: p.Version, Body: body, FetchedAt: now})
		return p, nil
	case errors.Is(err, peer.ErrNotModified) && held != nil:
		held.FetchedAt = now
		c.storeLatest(ctx, key, *held)
		return profile.Parse(held.Body)
	case errors.Is(err, peer.ErrUnavailable) && held != nil && now.Sub(held.FetchedAt) < hardTTL:
		return profile.Parse(held.Body)
	}
	return profile.Profile{}, c.answer(err, false)
}

// Pinned serves a published version from the cache, which never changes, and renews its time to live.
func (c *Client) Pinned(ctx context.Context, tenantID uuid.UUID, version string) (profile.Profile, error) {
	var asked bool
	defer c.timed(time.Now(), &asked)
	key := pinnedKey(tenantID, version)
	raw, result := port.Lookup(ctx, c.cache, key)
	if result == port.CacheHit {
		if p, err := profile.Parse(raw); err == nil {
			c.metrics.CacheRequest(port.CacheProfile, port.CacheHit)
			c.cache.Set(ctx, key, raw, pinnedTTL)
			return p, nil
		}
		result = port.CacheMiss
	}
	c.metrics.CacheRequest(port.CacheProfile, result)
	asked = true
	body, err := c.fetch(ctx, tenantID, "?version="+url.QueryEscape(version))
	if err != nil {
		return profile.Profile{}, c.answer(err, true)
	}
	p, err := profile.Parse(body)
	if err != nil {
		return profile.Profile{}, errcode.Wrap(errcode.InternalError, "", err)
	}
	c.cache.Set(ctx, key, body, pinnedTTL)
	return p, nil
}

// timed records a resolution that began at start, whatever its answer: origin when the Domain Profile Service was
// asked, else cache.
func (c *Client) timed(start time.Time, asked *bool) {
	source := "cache"
	if *asked {
		source = "origin"
	}
	c.metrics.ProfileResolution(source, time.Since(start))
}

// Invalidate deletes the latest key of a tenant. An event with no tenant would delete every
// tenant's key, which port.Cache cannot scan for, so those keys expire by their soft time to live.
func (c *Client) Invalidate(ctx context.Context, tenantID *uuid.UUID) {
	if tenantID == nil {
		return
	}
	c.cache.Delete(ctx, LatestKey(*tenantID))
}

func (c *Client) storeLatest(ctx context.Context, key string, l latest) {
	raw, _ := json.Marshal(l)
	c.cache.Set(ctx, key, raw, hardTTL)
}

func (c *Client) fetch(ctx context.Context, tenantID uuid.UUID, query string) (json.RawMessage, error) {
	var body json.RawMessage
	err := c.peer.Do(ctx, peer.Call{
		Operation: "profile", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/domains/tender/profile" + query,
		Tenant: tenantID, Caller: peer.System, Timeout: c.timeout, Retries: 1, Response: &body,
	})
	return body, err
}

// answer maps a peer failure to the Tender answer of LLD §16.12.
func (c *Client) answer(err error, pinned bool) error {
	var se *peer.StatusError
	switch {
	case errors.Is(err, peer.ErrUnavailable):
		return errcode.Wrap(errcode.ProfileUnresolvable, "", err)
	case pinned && errors.As(err, &se) && se.Status == http.StatusNotFound:
		return errcode.Wrap(errcode.ProfileVersionNotFound, "", err)
	case errors.As(err, &se) && se.Status != http.StatusBadRequest:
		return c.peer.Unmapped(se)
	}
	return errcode.Wrap(errcode.InternalError, "", err)
}
