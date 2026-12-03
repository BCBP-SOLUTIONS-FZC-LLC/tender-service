// Package tenderacl is the client of the Tender ACL Service's grant checks (LLD §16.3).
package tenderacl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// MaxBatch is the most pairs one batch check carries.
const MaxBatch = 50

// Client implements port.Grants.
type Client struct {
	peer  *peer.Client
	check time.Duration
}

// New returns the client. check is TENDER_ACL_CHECK_TIMEOUT (§16.1.2).
func New(p *peer.Client, check time.Duration) *Client {
	return &Client{peer: p, check: check}
}

type answer struct {
	HasAccess   bool       `json:"has_access"`
	AccessLevel string     `json:"access_level"`
	ExpiresAt   *time.Time `json:"expires_at"`
}

func (a answer) grant() access.Grant {
	if !a.HasAccess {
		return access.Grant{}
	}
	return access.Grant{Level: access.ParseLevel(a.AccessLevel), ExpiresAt: a.ExpiresAt}
}

// Check is the single-user grant check, with system-caller headers.
func (c *Client) Check(ctx context.Context, tenantID, tenderID, userID uuid.UUID, strong bool) (access.Grant, error) {
	path := fmt.Sprintf("/internal/tenants/%s/tenders/%s/acl/%s", tenantID, tenderID, userID)
	if strong {
		path += "?strong=true"
	}
	var a answer
	err := c.peer.Do(ctx, peer.Call{
		Method: http.MethodGet, Path: path, Tenant: tenantID, Caller: peer.System,
		Timeout: c.check, Retries: 1, Response: &a,
	})
	if err != nil {
		return access.Grant{}, mapError(err)
	}
	return a.grant(), nil
}

// BatchCheck answers up to MaxBatch pairs in request order.
func (c *Client) BatchCheck(ctx context.Context, tenantID uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	if len(pairs) > MaxBatch {
		return nil, fmt.Errorf("batch grant check of %d pairs exceeds %d", len(pairs), MaxBatch)
	}
	type item struct {
		TenderID uuid.UUID `json:"tender_id"`
		UserID   uuid.UUID `json:"user_id"`
	}
	req := struct {
		Items []item `json:"items"`
	}{}
	for _, p := range pairs {
		req.Items = append(req.Items, item{TenderID: p.TenderID, UserID: p.UserID})
	}
	var resp struct {
		Results []answer `json:"results"`
	}
	err := c.peer.Do(ctx, peer.Call{
		Method: http.MethodPost, Path: fmt.Sprintf("/internal/tenants/%s/acl/batch-check", tenantID),
		Tenant: tenantID, Caller: peer.System, Body: req, Timeout: c.check, Retries: 1, Response: &resp,
	})
	if err != nil {
		return nil, mapError(err)
	}
	if len(resp.Results) != len(pairs) {
		return nil, errcode.New(errcode.InternalError, "").With("peer", "tender_acl")
	}
	out := make([]access.Grant, len(resp.Results))
	for i, a := range resp.Results {
		out[i] = a.grant()
	}
	return out, nil
}

// mapError follows the answer table of §16.3: unavailability is 503
// TENDER_ACL_UNAVAILABLE, and a refused batch request is our fault, 500.
func mapError(err error) error {
	var se *peer.StatusError
	if errors.As(err, &se) {
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return errcode.Wrap(errcode.TenderAclUnavailable, "", err)
}
