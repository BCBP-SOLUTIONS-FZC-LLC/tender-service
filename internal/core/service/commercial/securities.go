package commercial

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type SecurityDeps struct {
	Tx        port.Transactor
	Store     portcomm.SecurityStore
	Documents portcomm.SecurityDocuments
	Tenders   portlc.TenderAccess
	Evidence  port.EvidenceLog
	Outbox    port.Outbox
	Writes    *write.Runner
}

// Securities keeps the bonds, guarantees and insurances of a Tender (§7.6.3).
type Securities struct {
	d     SecurityDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewSecurities(d SecurityDeps) *Securities {
	return &Securities{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// SecurityMove is a status route request (§5.2.6.2.5).
type SecurityMove struct {
	To         commercial.SecurityStatus
	DocumentID *uuid.UUID
	ValidUntil *string
}

// NewSecurity is a creation request (§5.2.6.2.2).
type NewSecurity struct {
	Kind   commercial.SecurityKind
	Fields commercial.SecurityFields
}

const resultSecurity = "security"

// List reads a page of the Tender's securities and reports whether more follow.
func (s *Securities) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portcomm.SecurityFilter) ([]commercial.Security, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	limit := f.Limit
	f.Limit++
	page, err := s.d.Store.ListSecurities(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(page) > limit
	if more {
		page = page[:limit]
	}
	return page, more, nil
}

func (s *Securities) Get(ctx context.Context, id identity.Identity, tenderID, securityID uuid.UUID) (commercial.Security, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.Security{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, securityID)
}

// Coverage compares each live security's validity end with the date it must cover (§7.6.3 rule 11).
func (s *Securities) Coverage(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (commercial.Coverage, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.Coverage{}, err
	}
	items, err := s.d.Store.SecurityCoverage(ctx, id.TenantID, tenderID)
	if err != nil {
		return commercial.Coverage{}, err
	}
	if items == nil {
		items = []commercial.CoverageItem{}
	}
	out := commercial.Coverage{AllCovered: true, Items: items}
	for _, it := range items {
		out.AllCovered = out.AllCovered && it.Covers
	}
	return out, nil
}

// Create records a request to Finance. A repeated key answers the first record (§10.3 rule 4).
func (s *Securities) Create(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in NewSecurity) (commercial.Security, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return commercial.Security{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if _, err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Security{}, false, err
	}
	rec := in.Fields.Apply(commercial.Security{
		ID: s.newID(), TenantID: id.TenantID, TenderID: tenderID, Kind: in.Kind, Status: commercial.SecurityRequested,
	})
	if bad := rec.CheckAmount(); len(bad) > 0 {
		return commercial.Security{}, false, errcode.New(errcode.ValidationFailed, "").WithFields(bad...)
	}
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		if err := s.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Store.InsertSecurity(ctx, rec); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.append(ctx, id, tenderID, commercial.EntrySecurityRecordMoved, commercial.SecurityMovedFacts(rec, "", commercial.SecurityRequested)); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 201, Type: resultSecurity, ID: rec.ID}, nil
	})
	if err != nil {
		return commercial.Security{}, false, err
	}
	got, err := s.read(ctx, id.TenantID, tenderID, res.ID)
	return got, replayed, err
}

// Update changes the descriptive fields of a record that is not released, expired or cancelled. The validity end and the
// status move through SetStatus only (§7.6.3 rule 7).
func (s *Securities) Update(ctx context.Context, id identity.Identity, tenderID, securityID uuid.UUID, version int64, f commercial.SecurityFields) (commercial.Security, error) {
	if _, err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Security{}, err
	}
	err := s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return err
		}
		cur, err := s.lock(ctx, id.TenantID, tenderID, securityID)
		if err != nil {
			return err
		}
		switch {
		case cur.Status.Terminal():
			return securityState(cur.Status)
		case cur.RecordVersion != version:
			return staleSecurity(cur.RecordVersion)
		}
		merged := f.Apply(cur)
		if bad := merged.CheckAmount(); len(bad) > 0 {
			return errcode.New(errcode.ValidationFailed, "").WithFields(bad...)
		}
		return s.d.Store.UpdateSecurityDetails(ctx, id.TenantID, version, merged)
	})
	if err != nil {
		return commercial.Security{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, securityID)
}

// SetStatus makes the moves of §7.6.3 rule 3. The Tender may be closed, because a release is recorded after a loss (rule 10).
func (s *Securities) SetStatus(ctx context.Context, id identity.Identity, tenderID, securityID uuid.UUID, version int64, m SecurityMove) (commercial.Security, error) {
	t, err := s.writable(ctx, id, tenderID)
	if err != nil && !isTenderClosed(err) {
		return commercial.Security{}, err
	}
	var holders []uuid.UUID
	if m.To == commercial.SecurityExtended && t.Restricted {
		holders = s.d.Tenders.Holders(ctx, t, id.UserID)
	}
	err = s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		cur, err := s.lock(ctx, id.TenantID, tenderID, securityID)
		if err != nil {
			return err
		}
		switch {
		case !commercial.RouteMove(cur.Status, m.To), m.To == commercial.SecurityReleased && !cur.Releasable():
			return securityState(cur.Status)
		case cur.RecordVersion != version:
			return staleSecurity(cur.RecordVersion)
		}
		var documentID *uuid.UUID
		var validUntil *string
		if commercial.FilesInstrument(m.To) {
			if err := s.filing(ctx, id.TenantID, tenderID, cur, m); err != nil {
				return err
			}
			documentID, validUntil = m.DocumentID, m.ValidUntil
		}
		if err := s.d.Store.SetSecurityStatus(ctx, id.TenantID, securityID, version, m.To, documentID, validUntil); err != nil {
			return err
		}
		// A cancellation is recorded once, as SecurityCancelled (LLD §7.6.15 rule 1).
		entry, facts := commercial.EntrySecurityRecordMoved, commercial.SecurityMovedFacts(cur, cur.Status, m.To)
		if m.To == commercial.SecurityCancelled {
			entry, facts = commercial.EntrySecurityCancelled, commercial.SecurityCancelledFacts(cur)
		}
		if err := s.append(ctx, id, tenderID, entry, facts); err != nil {
			return err
		}
		if documentID != nil {
			if err := s.d.Documents.MarkCited(ctx, id.TenantID, tenderID, []uuid.UUID{*documentID}); err != nil {
				return err
			}
		}
		if m.To == commercial.SecurityExtended {
			return s.announceMoved(ctx, locked, cur, *validUntil, holders)
		}
		return nil
	})
	if err != nil {
		return commercial.Security{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, securityID)
}

// filing checks the document version and the validity end a move to received or extended names (§7.6.3 rule 4). An
// amendment moves the validity end to a later date (§7.6.3 rule 3).
func (s *Securities) filing(ctx context.Context, tenantID, tenderID uuid.UUID, cur commercial.Security, m SecurityMove) error {
	invalidity := func(msg string) error {
		return errcode.New(errcode.SecurityValidityRequired, "").WithFields(errcode.FieldError{Field: "valid_until", Message: msg})
	}
	switch {
	case m.ValidUntil == nil:
		return invalidity("is required")
	case *m.ValidUntil < s.now().UTC().Format(time.DateOnly):
		return invalidity("is earlier than today")
	case m.To == commercial.SecurityExtended && cur.ValidUntil != nil && *m.ValidUntil <= *cur.ValidUntil:
		return invalidity("is not later than the current validity end")
	}
	bad := errcode.New(errcode.DocumentReferenceInvalid, "").WithFields(errcode.FieldError{
		Field: "document_version_id", Message: "is not a filed document version of the Tender",
	})
	if m.DocumentID == nil {
		return bad
	}
	doc, err := s.d.Documents.Get(ctx, tenantID, *m.DocumentID)
	switch {
	case errors.Is(err, documents.ErrNotFound):
		return bad
	case err != nil:
		return err
	case doc.TenderID == nil || *doc.TenderID != tenderID || doc.DeletedAt != nil || doc.PurgedAt != nil:
		return bad
	}
	return documents.Citable(doc)
}

// announceMoved enqueues TenderDeadlineMoved for an amendment that moved a security's validity end (§7.6.3 rule 9). The
// holders of a restricted Tender were read before the transaction (§6.2.3.1).
func (s *Securities) announceMoved(ctx context.Context, t lifecycle.Tender, cur commercial.Security, validUntil string, holders []uuid.UUID) error {
	var working []uuid.UUID
	if !t.Restricted {
		var err error
		if working, err = s.d.Tenders.WorkingDepartments(ctx, t.TenantID, t.ID); err != nil {
			return err
		}
	}
	newAt, err := endOfDay(validUntil)
	if err != nil {
		return err
	}
	var prev *time.Time
	if cur.ValidUntil != nil {
		p, err := endOfDay(*cur.ValidUntil)
		if err != nil {
			return err
		}
		prev = &p
	}
	p := lifecycle.DeadlineMovedEvent(t.ID, lifecycle.DeadlineSecurityValidity, lifecycle.SourceSecurityAmendment, prev, newAt, s.now())
	p["subject_id"], p["caused_by_id"] = cur.ID, cur.ID
	p["recipients"] = lifecycle.Recipients(t.Restricted, working, holders)
	return s.d.Outbox.Enqueue(ctx, port.Event{Type: lifecycle.EventDeadlineMoved, TenantID: t.TenantID, OrderingKey: t.ID,
		Subject: t.ID.String(), Payload: p})
}

// endOfDay is the last second of an ISO date in UTC, as the offer validity end of a decision is (§7.4.5).
func endOfDay(date string) (time.Time, error) {
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return time.Time{}, err
	}
	return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 0, time.UTC), nil
}

// writable admits a Tender/BD user or a Tender Admin with edit standing (§7.6.3 rule 1). A closed Tender is returned with
// TENDER_CLOSED, which the moves of rule 10 pass over.
func (s *Securities) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return t, err
	}
	if err := s.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return t, err
	}
	if t.State.Closed() {
		return t, errcode.New(errcode.TenderClosed, "")
	}
	return t, nil
}

func isTenderClosed(err error) bool {
	e, ok := errcode.As(err)
	return ok && e.Code == errcode.TenderClosed
}

func (s *Securities) lockOpen(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	locked, err := s.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	if locked.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

// read answers a record of the Tender; another Tender's record is not found.
func (s *Securities) read(ctx context.Context, tenantID, tenderID, securityID uuid.UUID) (commercial.Security, error) {
	got, err := s.d.Store.GetSecurity(ctx, tenantID, securityID)
	return belonging(got, err, tenderID)
}

func (s *Securities) lock(ctx context.Context, tenantID, tenderID, securityID uuid.UUID) (commercial.Security, error) {
	got, err := s.d.Store.LockSecurity(ctx, tenantID, securityID)
	return belonging(got, err, tenderID)
}

func belonging(got commercial.Security, err error, tenderID uuid.UUID) (commercial.Security, error) {
	switch {
	case errors.Is(err, commercial.ErrNotFound):
		return commercial.Security{}, errcode.New(errcode.SecurityNotFound, "")
	case err != nil:
		return commercial.Security{}, err
	case got.TenderID != tenderID:
		return commercial.Security{}, errcode.New(errcode.SecurityNotFound, "")
	}
	return got, nil
}

func (s *Securities) append(ctx context.Context, id identity.Identity, tenderID uuid.UUID, entry string, facts map[string]any) error {
	return s.appendAs(ctx, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, id.RequestID, id.TenantID, tenderID, entry, facts)
}

func (s *Securities) appendAs(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, entry string,
	facts map[string]any,
) error {
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: entry,
		Actor: actor, Payload: facts, TraceID: traceID,
	})
	return err
}

func securityState(status commercial.SecurityStatus) error {
	return errcode.New(errcode.SecurityStateInvalid, "").With("status", string(status))
}

func staleSecurity(current int64) error {
	return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current)
}
