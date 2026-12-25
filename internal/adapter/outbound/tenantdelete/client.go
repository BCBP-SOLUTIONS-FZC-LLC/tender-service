// Package tenantdelete calls the mesh-only deletion of a departing tenant's data at the Domain Profile, Company Records,
// Tender Reporting and Email Intake services (LLD §19.6 destruction step 2, §16.12, §16.14, §16.19, §16.20).
package tenantdelete

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var (
	_ portlc.TenantDeleter = (*Client)(nil)
	_ portlc.TenantDeleter = NotDeployed{}
)

// The deletion routes of the peers, each `DELETE /api/v1/internal/tenants/{tenant_id}<suffix>`.
const (
	DomainProfileOverrides = "/overrides"
	CompanyRecordsRecords  = "/records"
	ReportingReadModel     = "/read-model"
	MailRecords            = "/records"
)

// NotDeployed stands for a peer that is not part of the deployment: its deletion is recorded as not applicable, so the
// departure goes on to the key destruction (LLD §19.6 destruction step 2).
type NotDeployed struct {
	Peer string
	Log  port.Logger
}

func (n NotDeployed) DeleteTenantData(_ context.Context, tenantID uuid.UUID) error {
	n.Log.Info("departure delete not applicable", map[string]any{
		"tenant_id": tenantID.String(), "peer": n.Peer, "outcome": "not_applicable",
	})
	return nil
}

type Client struct {
	peer    *peer.Client
	suffix  string
	timeout time.Duration
	absent  bool
}

// New is the deletion at a peer. absentIsDone makes a 404 count as done, for a peer that answers it for a tenant it never
// held (Domain Profile, §16.12).
func New(p *peer.Client, suffix string, timeout time.Duration, absentIsDone bool) *Client {
	return &Client{peer: p, suffix: suffix, timeout: timeout, absent: absentIsDone}
}

// DeleteTenantData answers nil on 204. The call carries the system-caller headers, deletes in the peer's own batches and
// is safe to repeat, so the departure job repeats it until it answers 204 and no retry is made here.
func (c *Client) DeleteTenantData(ctx context.Context, tenantID uuid.UUID) error {
	err := c.peer.Do(ctx, peer.Call{
		Operation: "delete_tenant", Method: http.MethodDelete, Path: "/api/v1/internal/tenants/" + tenantID.String() + c.suffix, Tenant: tenantID,
		Caller: peer.System, Timeout: c.timeout, Only: http.StatusNoContent,
	})
	var se *peer.StatusError
	if c.absent && errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete tenant data %s: %w", c.suffix, err)
	}
	return nil
}
