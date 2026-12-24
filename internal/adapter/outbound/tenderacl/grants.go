package tenderacl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type entryJSON struct {
	UserID        uuid.UUID  `json:"user_id"`
	AccessLevel   string     `json:"access_level"`
	ExpiresAt     *time.Time `json:"expires_at"`
	Reason        *string    `json:"reason"`
	GrantedBy     uuid.UUID  `json:"granted_by"`
	CreatedAt     time.Time  `json:"created_at"`
	RecordVersion int64      `json:"record_version"`
}

func (e entryJSON) grant() lifecycle.AccessGrant {
	return lifecycle.AccessGrant{
		UserID: e.UserID, Level: access.ParseLevel(e.AccessLevel), ExpiresAt: e.ExpiresAt, Reason: e.Reason,
		GrantedBy: e.GrantedBy, CreatedAt: e.CreatedAt, RecordVersion: e.RecordVersion,
	}
}

func aclPath(tenantID, tenderID uuid.UUID) string {
	return fmt.Sprintf("/api/v1/tenants/%s/tenders/%s/acl", tenantID, tenderID)
}

// Grants reads one page of a Tender's grant list with the acting person's identity: the list route admits a Tender
// Admin, a Tenant Admin or the Tenant Owner, and refuses the system caller (§16.3).
func (c *Client) Grants(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error) {
	return c.grantPage(identity.With(ctx, caller), caller.TenantID, aclPath(caller.TenantID, tenderID), peer.Person, limit, offset)
}

// SystemGrants reads one page of a Tender's grant list as the system caller, on the internal list route beside the
// single grant check (§16.3).
func (c *Client) SystemGrants(ctx context.Context, tenantID, tenderID uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error) {
	return c.grantPage(ctx, tenantID, fmt.Sprintf("/internal/tenants/%s/tenders/%s/acl", tenantID, tenderID), peer.System, limit, offset)
}

func (c *Client) grantPage(ctx context.Context, tenantID uuid.UUID, path string, caller peer.Caller, limit, offset int) ([]lifecycle.AccessGrant, bool, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
	var resp struct {
		Entries []entryJSON `json:"entries"`
		HasMore bool        `json:"has_more"`
	}
	err := c.peer.Do(ctx, peer.Call{
		Operation: "list_grants", Method: http.MethodGet, Path: path + "?" + q.Encode(), Tenant: tenantID, Caller: caller,
		Timeout: c.list, Retries: 1, Response: &resp,
	})
	if err != nil {
		return nil, false, c.mapGrantError(err)
	}
	out := make([]lifecycle.AccessGrant, len(resp.Entries))
	for i, e := range resp.Entries {
		out[i] = e.grant()
	}
	return out, resp.HasMore, nil
}

// Grant mints a grant with the acting person's identity. The route takes no
// key, so a repeat is decided against the grant list (§16.3).
func (c *Client) Grant(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	body := map[string]any{"user_id": g.UserID, "access_level": g.Level.String(), "reason": g.Reason, "expires_at": g.ExpiresAt}
	var out entryJSON
	err := c.peer.Do(identity.With(ctx, caller), peer.Call{
		Operation: "put_grant", Method: http.MethodPost, Path: aclPath(caller.TenantID, tenderID), Tenant: caller.TenantID, Caller: peer.Person,
		Body: body, Timeout: c.writes, Response: &out,
	})
	if err != nil {
		return lifecycle.AccessGrant{}, c.mapGrantError(err)
	}
	return out.grant(), nil
}

func (c *Client) Revoke(ctx context.Context, caller identity.Identity, tenderID, userID uuid.UUID, version int64) error {
	err := c.peer.Do(identity.With(ctx, caller), peer.Call{
		Operation: "delete_grant", Method: http.MethodDelete, Path: aclPath(caller.TenantID, tenderID) + "/" + userID.String(), Tenant: caller.TenantID,
		Caller: peer.Person, Body: map[string]any{"record_version": version}, Timeout: c.writes,
	})
	return c.mapGrantError(err)
}

func (c *Client) mapGrantError(err error) error {
	if err == nil {
		return nil
	}
	var se *peer.StatusError
	if !errors.As(err, &se) {
		return errcode.Wrap(errcode.TenderACLUnavailable, "", err)
	}
	switch se.Code {
	case "DUPLICATE_GRANT":
		return lifecycle.ErrGrantExists
	case "OPTIMISTIC_LOCK_CONFLICT":
		return lifecycle.ErrGrantChanged
	case "GRANTEE_NOT_ACTIVE_MEMBER":
		return errcode.Wrap(errcode.GranteeNotActiveMember, "", err)
	case "INVALID_ACCESS_LEVEL", "INVALID_EXPIRY", "INVALID_REASON":
		return errcode.Wrap(errcode.GrantInvalid, "", err)
	case "INSUFFICIENT_ROLE":
		return errcode.Wrap(errcode.RoleInsufficient, "", err)
	}
	if se.Status >= http.StatusInternalServerError {
		return errcode.Wrap(errcode.TenderACLUnavailable, "", err)
	}
	return c.peer.Unmapped(se)
}
