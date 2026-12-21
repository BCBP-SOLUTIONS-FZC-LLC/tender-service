package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

// ExportRecord is one record of its own in the reporting export: a Submission record, a counterparty response, a
// decision or a sealed Deliverable approval, with the last sequence of its Tender's chain.
type ExportRecord struct {
	Type          string
	ID            uuid.UUID
	TenderID      uuid.UUID
	DeliverableID *uuid.UUID
	Kind          *string
	State         *string
	OccurredAt    time.Time
	ChainSeq      int64
}

// ExportExchangeRates is the one item of the exchange_rates kind (§7.6.13 item 2). A tenant with no settings row has
// no base currency, no rates, version 0 and no ChangedAt.
type ExportExchangeRates struct {
	BaseCurrency    *string
	Rates           []commercial.ExchangeRate
	SettingsVersion int64
	ChangedAt       *time.Time
}

// ExportStore reads the records and outcome records of the reporting export, each page ordered by id after the id when
// given. An outcome keeps the chain sequence stored on the record. ExportExchangeRates reads the tenant's settings row.
type ExportStore interface {
	ExportRecords(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]ExportRecord, error)
	ExportOutcomes(ctx context.Context, tenantID uuid.UUID, after *uuid.UUID, limit int) ([]commercial.Outcome, error)
	ExportExchangeRates(ctx context.Context, tenantID uuid.UUID) (ExportExchangeRates, error)
}
