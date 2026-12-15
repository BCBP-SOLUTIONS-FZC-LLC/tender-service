package consumer

import (
	"context"
	"errors"

	"github.com/google/uuid"

	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

// CopyApplier reads one Company Records event and writes it into the copy, in the inbox transaction.
type CopyApplier interface {
	ApplyEvent(ctx context.Context, tenantID uuid.UUID, eventType string, data []byte) error
}

// CompanyRecordsHandlers are the Commercial handlers of the companyrecords queue (§6.3.3). A payload the service
// cannot read, or one that names no tenant, is poison.
func CompanyRecordsHandlers(a CopyApplier) map[string][]Handler {
	apply := func(ctx context.Context, ev Event, _ any) ([]string, error) {
		err := a.ApplyEvent(ctx, ev.TenantID, ev.Type, ev.Data)
		if errors.Is(err, svccomm.ErrInvalidCopy) {
			return nil, errors.Join(ErrPoison, err)
		}
		return nil, err
	}
	handlers := make(map[string][]Handler, len(svccomm.CopyEventTypes))
	for _, t := range svccomm.CopyEventTypes {
		handlers[t] = []Handler{{Apply: apply}}
	}
	return handlers
}
