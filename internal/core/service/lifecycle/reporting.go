package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// ExportKind is the record kind a page of the reporting export holds.
type ExportKind string

const (
	ExportTender      ExportKind = "tender"
	ExportDeliverable ExportKind = "deliverable"
	ExportSection     ExportKind = "section"
	ExportRecord      ExportKind = "record"
	ExportOutcome     ExportKind = "outcome"
	// ExportExchangeRates is always one page of one item, whatever the cursor and limit (§7.6.13 item 2).
	ExportExchangeRates ExportKind = "exchange_rates"
)

// ExportPage is one page of the reporting export. Only the slice of its Kind is set. Next is the id the next page
// starts after, nil on the last page.
type ExportPage struct {
	Kind         ExportKind
	AsOf         time.Time
	Tenders      []portlc.ExportTender
	Deliverables []portauth.ExportDeliverable
	Sections     []portauth.ExportSection
	Records      []portcomm.ExportRecord
	Outcomes     []commercial.Outcome
	// ExchangeRates is the one item of the exchange_rates kind.
	ExchangeRates *portcomm.ExportExchangeRates
	Next          *uuid.UUID
}

// Reporting answers the reporting export of the Tender Reporting Service (§7.6.13).
type Reporting struct {
	tx         port.SnapshotRunner
	tenders    portlc.ExportStore
	authoring  portauth.ExportStore
	commercial portcomm.ExportStore
}

func NewReporting(tx port.SnapshotRunner, tenders portlc.ExportStore, authoring portauth.ExportStore, commercial portcomm.ExportStore) *Reporting {
	return &Reporting{tx: tx, tenders: tenders, authoring: authoring, commercial: commercial}
}

// Page reads one page of the kind after the id, at most limit items, in one repeatable-read transaction (§7.6.13 steps 2
// and 3). One more row than the page holds is read, to know whether a next page exists.
func (s *Reporting) Page(ctx context.Context, id identity.Identity, kind ExportKind, after *uuid.UUID, limit int) (ExportPage, error) {
	page := ExportPage{Kind: kind}
	probe := limit + 1
	err := s.tx.RunSnapshot(ctx, func(ctx context.Context) error {
		// The first statement takes the snapshot and reads the transaction's start time from the database's own clock,
		// so every row reflects the database at or after as_of (LLD §7.6.13 step 2).
		var err error
		if page.AsOf, err = s.tenders.SnapshotTime(ctx); err != nil {
			return err
		}
		switch kind {
		case ExportTender:
			var rows []portlc.ExportTender
			if rows, err = s.tenders.ExportTenders(ctx, id.TenantID, after, probe); err == nil {
				page.Tenders, page.Next = cut(rows, limit, func(r portlc.ExportTender) uuid.UUID { return r.ID })
			}
		case ExportDeliverable:
			var rows []portauth.ExportDeliverable
			if rows, err = s.authoring.ExportDeliverables(ctx, id.TenantID, after, probe); err == nil {
				page.Deliverables, page.Next = cut(rows, limit, func(r portauth.ExportDeliverable) uuid.UUID { return r.ID })
			}
		case ExportSection:
			var rows []portauth.ExportSection
			if rows, err = s.authoring.ExportSections(ctx, id.TenantID, after, probe); err == nil {
				page.Sections, page.Next = cut(rows, limit, func(r portauth.ExportSection) uuid.UUID { return r.ID })
			}
		case ExportRecord:
			var rows []portcomm.ExportRecord
			if rows, err = s.commercial.ExportRecords(ctx, id.TenantID, after, probe); err == nil {
				page.Records, page.Next = cut(rows, limit, func(r portcomm.ExportRecord) uuid.UUID { return r.ID })
			}
		case ExportOutcome:
			var rows []commercial.Outcome
			if rows, err = s.commercial.ExportOutcomes(ctx, id.TenantID, after, probe); err == nil {
				page.Outcomes, page.Next = cut(rows, limit, func(r commercial.Outcome) uuid.UUID { return r.ID })
			}
		case ExportExchangeRates:
			var item portcomm.ExportExchangeRates
			if item, err = s.commercial.ExportExchangeRates(ctx, id.TenantID); err == nil {
				page.ExchangeRates = &item
			}
		default:
			err = errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "kind", Message: "is not a record kind"})
		}
		return err
	})
	if err != nil {
		return ExportPage{}, err
	}
	return page, nil
}

// cut keeps the first limit rows. A row beyond them proves a next page, which starts after the last row kept.
func cut[T any](rows []T, limit int, id func(T) uuid.UUID) ([]T, *uuid.UUID) {
	if len(rows) <= limit {
		return rows, nil
	}
	next := id(rows[limit-1])
	return rows[:limit], &next
}
