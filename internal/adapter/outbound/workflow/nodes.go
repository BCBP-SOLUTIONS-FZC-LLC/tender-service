package workflow

import (
	"context"
	"net/url"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.NodeCompleter = (*Execution)(nil)

// CompleteNode posts the outside answer to a receive node of an instance as the system caller, for the tenant of the
// caller's identity; the engine checks no person and answers 202 when it accepts the signal (§16.2.1, §7.4.18 step 12).
func (e *Execution) CompleteNode(ctx context.Context, caller identity.Identity, instanceID uuid.UUID, nodeKey string,
	variables map[string]any, k string,
) error {
	return e.internal(ctx, caller.TenantID, "/api/v1/internal/instances/"+instanceID.String()+"/nodes/"+url.PathEscape(nodeKey)+"/complete",
		map[string]any{"variables": variables}, k, e.classify)
}
