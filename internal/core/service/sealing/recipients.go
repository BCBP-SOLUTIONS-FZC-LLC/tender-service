package sealing

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// recipients are the stream gateway recipients of a Submission or response event: the working departments of an ordinary
// Tender and the issuer; on a restricted Tender users only, the issuer and the business-development owner (§6.2.4.3).
func recipients(ctx context.Context, tenders portlc.TenderAccess, t lifecycle.Tender, issuer uuid.UUID) ([]map[string]any, error) {
	out := []map[string]any{}
	if t.Restricted {
		out = append(out, map[string]any{"kind": "user", "id": issuer})
		if t.BDOwnerUserID != nil && *t.BDOwnerUserID != issuer {
			out = append(out, map[string]any{"kind": "user", "id": *t.BDOwnerUserID})
		}
		return out, nil
	}
	departments, err := tenders.WorkingDepartments(ctx, t.TenantID, t.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range departments {
		out = append(out, map[string]any{"kind": "department", "id": d})
	}
	return append(out, map[string]any{"kind": "user", "id": issuer}), nil
}
