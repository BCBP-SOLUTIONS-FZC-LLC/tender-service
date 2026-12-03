package workflow

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

type Definition struct {
	peer    *peer.Client
	timeout time.Duration
}

func NewDefinition(p *peer.Client, timeout time.Duration) *Definition {
	return &Definition{peer: p, timeout: timeout}
}

func (d *Definition) Workflow(ctx context.Context, caller identity.Identity, workflowID uuid.UUID) (portlc.Workflow, error) {
	var out struct {
		ID              uuid.UUID  `json:"id"`
		ActiveVersionID *uuid.UUID `json:"active_version_id"`
	}
	err := d.peer.Do(identity.With(ctx, caller), peer.Call{
		Method: http.MethodGet, Path: "/api/v1/workflows/" + workflowID.String() + "?versions_limit=1",
		Tenant: caller.TenantID, Caller: peer.Person, Timeout: d.timeout, Retries: 1, Response: &out,
	})
	var se *peer.StatusError
	switch {
	case err == nil:
		return portlc.Workflow{ID: out.ID, PublishedVersion: out.ActiveVersionID}, nil
	case errors.As(err, &se) && se.Status == http.StatusNotFound:
		return portlc.Workflow{}, errcode.New(errcode.WorkflowNotFound, "")
	}
	return portlc.Workflow{}, errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
}
