package sealing

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// RecordSealer seals the canonical record of a decision or a Submission record: it serialises the value as RFC 8785 JSON,
// signs its SHA-256 with the tenant's sealing key and timestamps the signature (§7.4.1 steps 1 to 4, §7.4.3).
type RecordSealer interface {
	Record(ctx context.Context, tenantID uuid.UUID, v any) (sealing.Seal, error)
}
