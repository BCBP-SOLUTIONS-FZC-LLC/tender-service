package commercial

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Copies keeps the copy of the Company Records Service's clients, vendors and library versions (§6.3.3, §7.6.1).
type Copies struct {
	store portcomm.CopyStore
	cited portcomm.CopyCiter
}

func NewCopies(store portcomm.CopyStore, cited portcomm.CopyCiter) *Copies {
	return &Copies{store: store, cited: cited}
}

// CopyEventTypes are the Company Records event types the copy consumes (§6.3.3).
var CopyEventTypes = []string{commercial.EventClientChanged, commercial.EventVendorChanged, commercial.EventLibraryItemVersioned}

// ErrInvalidCopy marks a Company Records payload that cannot be read; no redelivery can apply it.
var ErrInvalidCopy = errors.New("commercial: invalid company record payload")

// ApplyEvent reads one Company Records event of the given type and applies it, in the caller's transaction.
func (c *Copies) ApplyEvent(ctx context.Context, tenantID uuid.UUID, eventType string, data []byte) error {
	if tenantID == uuid.Nil {
		return fmt.Errorf("%w: no tenant", ErrInvalidCopy)
	}
	epoch, r, err := commercial.ParseCopyRecord(eventType, data)
	if err != nil {
		return errors.Join(ErrInvalidCopy, err)
	}
	return c.Apply(ctx, tenantID, epoch, r)
}

// Apply writes one Company Records event into the copy, in the caller's transaction (§6.3.3 Handler).
func (c *Copies) Apply(ctx context.Context, tenantID uuid.UUID, epoch int, r commercial.CopyRecord) error {
	if err := c.store.EnsureState(ctx, tenantID); err != nil {
		return err
	}
	state, err := c.store.LockState(ctx, tenantID)
	if err != nil {
		return err
	}
	switch state.Step(epoch) {
	case commercial.EpochIgnore:
		return nil
	case commercial.EpochFirst:
		err = c.store.SetFirstEpoch(ctx, tenantID, epoch)
	case commercial.EpochRaise:
		err = c.store.RequestResync(ctx, tenantID, epoch)
	case commercial.EpochCurrent:
	}
	if err != nil {
		return err
	}
	return writeCopy(ctx, c.store, c.cited, tenantID, epoch, r)
}

// writeCopy upserts one copy row and marks cited the tenant-level document versions it names.
func writeCopy(ctx context.Context, store portcomm.CopyStore, cited portcomm.CopyCiter, tenantID uuid.UUID, epoch int,
	r commercial.CopyRecord,
) error {
	if err := store.Upsert(ctx, tenantID, epoch, r); err != nil {
		return err
	}
	if ids := r.DocumentVersionIDs(); len(ids) > 0 {
		return cited.MarkTenantLevelCited(ctx, tenantID, ids)
	}
	return nil
}

// Resync constants (§6.3.3, §15.2).
const (
	ResyncBatch       = 5
	ResyncLease       = 2 * time.Minute
	ResyncTerminalTry = 24
	resyncFailureCode = "COMPANY_RECORDS_UNAVAILABLE"
)

// ResyncDeps are the collaborators of the resynchronisation job.
type ResyncDeps struct {
	Tx       port.Transactor
	Store    portcomm.CopyStore
	Cited    portcomm.CopyCiter
	Records  portcomm.RecordsSource
	Failures portlc.FailureRecorder
	Log      port.Logger
}

// Resync is the company_copy_resync job: it replaces a tenant's copy from the records read after a Company Records
// restore or a restore of this database (§6.3.3 Resynchronisation).
type Resync struct {
	d ResyncDeps
}

func NewResync(d ResyncDeps) *Resync { return &Resync{d: d} }

// RunOnce claims the due tenants and resynchronises each; it returns how many it completed.
func (r *Resync) RunOnce(ctx context.Context) (int, error) {
	claims, err := r.d.Store.ClaimResyncs(ctx, ResyncBatch, ResyncLease)
	if err != nil {
		return 0, err
	}
	done := 0
	// One tenant's failure leaves the other claimed tenants to be resynchronised; the run answers it at its end.
	var errs []error
	for _, c := range claims {
		records, err := r.read(ctx, c.TenantID)
		if err != nil {
			r.d.Log.Warn("company copy records read failed", map[string]any{"tenant_id": c.TenantID, "error": err.Error()})
			errs = append(errs, r.postpone(ctx, c.TenantID, resyncFailureCode))
			continue
		}
		if err := r.replace(ctx, c, records); err != nil {
			r.d.Log.Warn("company copy write failed", map[string]any{"tenant_id": c.TenantID, "error": err.Error()})
			errs = append(errs, err, r.postpone(ctx, c.TenantID, errcode.InternalError.Name()))
			continue
		}
		done++
	}
	return done, errors.Join(errs...)
}

// read pages through the records read outside any transaction, extending the claim's lease after each page.
func (r *Resync) read(ctx context.Context, tenantID uuid.UUID) ([]commercial.CopyRecord, error) {
	var records []commercial.CopyRecord
	cursor := ""
	for {
		page, err := r.d.Records.RecordsPage(ctx, tenantID, cursor)
		if err != nil {
			return nil, err
		}
		records = append(records, page.Records...)
		if err := r.d.Store.ExtendResyncLease(ctx, tenantID, ResyncLease); err != nil {
			return nil, err
		}
		if page.NextCursor == "" {
			return records, nil
		}
		cursor = page.NextCursor
	}
}

// replace writes every record at the target epoch and retires what the read no longer returned, in one transaction.
func (r *Resync) replace(ctx context.Context, c portcomm.ResyncClaim, records []commercial.CopyRecord) error {
	return r.d.Tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
		if _, err := r.d.Store.LockState(ctx, c.TenantID); err != nil {
			return err
		}
		for _, rec := range records {
			if err := writeCopy(ctx, r.d.Store, r.d.Cited, c.TenantID, c.TargetEpoch, rec); err != nil {
				return err
			}
		}
		if err := r.d.Store.RetireBefore(ctx, c.TenantID, c.TargetEpoch); err != nil {
			return err
		}
		return r.d.Store.CompleteResync(ctx, c.TenantID, c.TargetEpoch, c.ClaimedAt)
	})
}

// postpone schedules the tenant's next attempt and records the terminal failure once, at the 24th failed attempt, with
// the code of that attempt's failure (§6.3.3, §15.2).
func (r *Resync) postpone(ctx context.Context, tenantID uuid.UUID, code string) error {
	return r.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		attempts, err := r.d.Store.DeferResync(ctx, tenantID)
		if err != nil || attempts != ResyncTerminalTry {
			return err
		}
		return r.d.Failures.Record(ctx, portlc.TerminalFailure{
			TenantID: tenantID, Operation: commercial.OperationCompanyCopyResync, Inputs: map[string]any{},
			Attempts: attempts, ErrorCode: code, At: time.Now(),
		})
	})
}
