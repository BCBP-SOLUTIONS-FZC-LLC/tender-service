package platformsealing

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var _ portseal.RecordSealer = (*Records)(nil)

// Records seals the canonical record of a decision or a Submission record with the library's record sealer.
type Records struct{ r *seal.RecordSealer }

func NewRecords(r *seal.RecordSealer) *Records { return &Records{r: r} }

// Record gives back the whole seal the library made. SealedAt is cut to the microseconds the database keeps, so the time
// a seal records equals the time read back from its row.
func (r *Records) Record(ctx context.Context, tenantID uuid.UUID, v any) (sealing.Seal, error) {
	s, err := r.r.Record(ctx, tenantID, v)
	if err != nil {
		return sealing.Seal{}, mapError(err)
	}
	return sealing.Seal{
		Version: s.Version, Canonical: s.Canonical, Hash: s.Hash, Signature: s.Signature, KeyVersion: s.KeyVersion, Token: s.Token,
		TSAProfile: string(s.TSAProfile), SealedAt: s.SealedAt.UTC().Truncate(time.Microsecond),
	}, nil
}
