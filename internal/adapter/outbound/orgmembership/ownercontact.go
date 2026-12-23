package orgmembership

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.OwnerContacts = (*OwnerContacts)(nil)

// ErrNoOwnerAddress is a tenant none of whose active Tenant Owners has an email address.
var ErrNoOwnerAddress = errors.New("no Tenant Owner has an email address")

// OwnerContacts reads a tenant's Tenant Owner contact address: Org and Membership names the active owners, and User
// Profile gives the address of each (LLD §16.4). Both calls carry the system-caller headers, take one retry and run under the
// timeout of the Org and Membership peer.
type OwnerContacts struct {
	org, profile *peer.Client
	timeout      time.Duration
}

func NewOwnerContacts(org, profile *peer.Client, timeout time.Duration) *OwnerContacts {
	return &OwnerContacts{org: org, profile: profile, timeout: timeout}
}

// OwnerEmail answers the address of the first active owner, by user id, that has one.
func (o *OwnerContacts) OwnerEmail(ctx context.Context, tenantID uuid.UUID) (string, error) {
	var owners struct {
		OwnerUserIDs []uuid.UUID `json:"owner_user_ids"`
	}
	err := o.org.Do(ctx, peer.Call{
		Operation: "owner_contact", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/owner-contact", Tenant: tenantID,
		Caller: peer.System, Timeout: o.timeout, Retries: 1, Response: &owners,
	})
	if err != nil {
		return "", fmt.Errorf("owner contact read: %w", err)
	}
	if len(owners.OwnerUserIDs) == 0 {
		return "", ErrNoOwnerAddress
	}
	var users struct {
		Users []struct {
			UserID uuid.UUID `json:"user_id"`
			Email  *string   `json:"email"`
			Status string    `json:"status"`
		} `json:"users"`
	}
	err = o.profile.Do(ctx, peer.Call{
		Operation: "notification_context", Method: http.MethodPost, Path: "/api/v1/internal/users:notification-context", Tenant: tenantID, Caller: peer.System,
		Body:    map[string]any{"tenant_id": tenantID, "user_ids": owners.OwnerUserIDs},
		Timeout: o.timeout, Retries: 1, Response: &users,
	})
	if err != nil {
		return "", fmt.Errorf("notification context read: %w", err)
	}
	// The answer is not in request order, so the owner with the least user id that has an address is the stable choice.
	slices.SortFunc(users.Users, func(a, b struct {
		UserID uuid.UUID `json:"user_id"`
		Email  *string   `json:"email"`
		Status string    `json:"status"`
	}) int {
		return slices.Compare(a.UserID[:], b.UserID[:])
	})
	for _, u := range users.Users {
		if u.Status == "active" && u.Email != nil && *u.Email != "" {
			return *u.Email, nil
		}
	}
	return "", ErrNoOwnerAddress
}
