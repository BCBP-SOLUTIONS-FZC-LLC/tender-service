// Package commercial holds the use cases of the Commercial Records module (LLD §7.6) that phase 1 builds.
package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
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

const resultComplianceItem = "compliance_item"

type ComplianceDeps struct {
	Tx       port.Transactor
	Store    portcomm.ComplianceStore
	Tenders  portlc.TenderAccess
	Crypto   port.Encrypter
	Evidence port.EvidenceLog
	Writes   *write.Runner
	// Risk and Log are optional. With no Risk a deviation write computes no Risk Profile version.
	Risk port.RiskRecompute
	Log  port.Logger
}

// Compliance records, changes, withdraws and restores the compliance items of a Tender (§7.6.10).
type Compliance struct {
	d     ComplianceDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewCompliance(d ComplianceDeps) *Compliance {
	return &Compliance{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// NewItem is a creation request (§5.2.6.4.2).
type NewItem struct {
	FromContractReview  bool
	FieldKey            *string
	PackageID           *uuid.UUID
	Statement           commercial.Statement
	PositionResult      *string
	Handling            *string
	SectionID           *uuid.UUID
	ClarificationItemID *uuid.UUID
	Text                commercial.Text
}

// List reads a page of the Tender's items and reports whether more follow.
func (s *Compliance) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portcomm.ComplianceFilter) ([]commercial.Item, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	limit := f.Limit
	f.Limit++
	items, err := s.d.Store.List(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	return items, more, s.open(ctx, id.TenantID, items)
}

func (s *Compliance) Get(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (commercial.Item, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.Item{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, itemID)
}

// Create records an item. A repeated key answers the first item before any check (§10.3 rule 4).
func (s *Compliance) Create(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in NewItem) (commercial.Item, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return commercial.Item{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	t, err := s.writable(ctx, id, tenderID, in.FromContractReview)
	if err != nil {
		return commercial.Item{}, false, err
	}
	it := commercial.Item{
		ID: s.newID(), TenantID: id.TenantID, TenderID: tenderID, FromContractReview: in.FromContractReview, FieldKey: in.FieldKey,
		PackageID: in.PackageID, Statement: in.Statement, PositionResult: in.PositionResult, Handling: in.Handling, SectionID: in.SectionID,
		ClarificationItemID: in.ClarificationItemID, RecordedBy: id.UserID, Text: in.Text,
	}
	if err := s.validate(ctx, it, it.PackageID, it.SectionID, it.ClarificationItemID); err != nil {
		return commercial.Item{}, false, err
	}
	if it.Protected, err = s.seal(ctx, id.TenantID, it.ID, it.Text); err != nil {
		return commercial.Item{}, false, err
	}
	assessing := t.State == lifecycle.StateAssessing
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if locked.State.Closed() {
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		assessing = locked.State == lifecycle.StateAssessing
		if err := s.d.Store.Insert(ctx, it); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 201, Type: resultComplianceItem, ID: it.ID}, nil
	})
	if err != nil {
		return commercial.Item{}, false, err
	}
	if replayed {
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if assessing && it.Deviation() {
		s.recompute(ctx, id.TenantID, tenderID)
	}
	got, err := s.reread(ctx, id.TenantID, tenderID, it.ID, it.Text)
	return got, false, err
}

// Update changes an item that is not withdrawn (§7.6.10 step 6).
func (s *Compliance) Update(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, version int64, p commercial.ItemPatch) (
	commercial.Item, error,
) {
	cur, err := s.current(ctx, id, tenderID, itemID)
	if err != nil {
		return commercial.Item{}, err
	}
	if err := guard(cur, version, false); err != nil {
		return commercial.Item{}, err
	}
	if !p.Touches() {
		return cur, nil
	}
	merged := p.Apply(cur)
	if err := s.validate(ctx, merged, p.PackageID.Value, p.SectionID.Value, p.ClarificationItemID.Value); err != nil {
		return commercial.Item{}, err
	}
	var protected *string
	if p.ChangesText() {
		merged.Text = p.ApplyText(cur.Text)
		sealed, err := s.seal(ctx, id.TenantID, itemID, merged.Text)
		if err != nil {
			return commercial.Item{}, err
		}
		protected = &sealed
	}
	var assessing bool
	err = s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		locked, row, err := s.lockedItem(ctx, id.TenantID, tenderID, itemID)
		if err != nil {
			return err
		}
		assessing = locked.State == lifecycle.StateAssessing
		if err := guard(row, version, false); err != nil {
			return err
		}
		return conflicting(s.d.Store.Update(ctx, id.TenantID, tenderID, itemID, version, p, protected), row.RecordVersion)
	})
	if err != nil {
		return commercial.Item{}, err
	}
	if assessing && (cur.Deviation() || merged.Deviation()) {
		s.recompute(ctx, id.TenantID, tenderID)
	}
	return s.reread(ctx, id.TenantID, tenderID, itemID, merged.Text)
}

// Withdraw removes an item from the matrix or the contract review and appends ComplianceItemWithdrawn (§7.6.10 step 7).
func (s *Compliance) Withdraw(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, version int64) (commercial.Item, error) {
	return s.toggle(ctx, id, tenderID, itemID, version, true)
}

// Restore undoes a withdrawal and appends ComplianceItemRestored.
func (s *Compliance) Restore(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, version int64) (commercial.Item, error) {
	return s.toggle(ctx, id, tenderID, itemID, version, false)
}

func (s *Compliance) toggle(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, version int64, withdraw bool) (commercial.Item, error) {
	cur, err := s.current(ctx, id, tenderID, itemID)
	if err != nil {
		return commercial.Item{}, err
	}
	if err := guard(cur, version, !withdraw); err != nil {
		return commercial.Item{}, err
	}
	entry := commercial.EntryRestored
	if withdraw {
		entry = commercial.EntryWithdrawn
	}
	var assessing bool
	err = s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		locked, row, err := s.lockedItem(ctx, id.TenantID, tenderID, itemID)
		if err != nil {
			return err
		}
		assessing = locked.State == lifecycle.StateAssessing
		if err := guard(row, version, !withdraw); err != nil {
			return err
		}
		at := s.now()
		if withdraw {
			err = s.d.Store.Withdraw(ctx, id.TenantID, tenderID, itemID, version, id.UserID, at)
		} else {
			err = s.d.Store.Restore(ctx, id.TenantID, tenderID, itemID, version)
		}
		if err := conflicting(err, row.RecordVersion); err != nil {
			return err
		}
		_, err = s.d.Evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: at, EntryType: entry,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: commercial.ToggleFacts(row, id.UserID, at),
			TraceID: id.RequestID,
		})
		return err
	})
	if err != nil {
		return commercial.Item{}, err
	}
	if assessing && cur.Deviation() {
		s.recompute(ctx, id.TenantID, tenderID)
	}
	return s.reread(ctx, id.TenantID, tenderID, itemID, cur.Text)
}

// writable admits a caller who may record or change an item of the kind, on a Tender that is not closed (§7.6.10 step 1).
func (s *Compliance) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fromContractReview bool) (lifecycle.Tender, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return t, err
	}
	if err := s.requireWriter(ctx, id, fromContractReview); err != nil {
		return t, err
	}
	if t.State.Closed() {
		return t, errcode.New(errcode.TenderClosed, "")
	}
	return t, nil
}

// requireWriter admits a Tender Admin, a Tender/BD user for a matrix item and a Contracts member for a contract-review
// deviation (§2.18.8 table).
func (s *Compliance) requireWriter(ctx context.Context, id identity.Identity, fromContractReview bool) error {
	if id.HasRole(identity.RoleTenderAdmin) {
		return nil
	}
	if !fromContractReview {
		return s.d.Tenders.RequireTenderBDOrAdmin(ctx, id)
	}
	level, err := s.d.Tenders.ContractsLevel(ctx, id)
	if err != nil {
		return err
	}
	if level == identity.LevelNone {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// current reads an item of a Tender the caller may change, with its text, and checks the caller's role for its kind.
func (s *Compliance) current(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (commercial.Item, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return commercial.Item{}, err
	}
	cur, err := s.read(ctx, id.TenantID, tenderID, itemID)
	if err != nil {
		return commercial.Item{}, err
	}
	if err := s.requireWriter(ctx, id, cur.FromContractReview); err != nil {
		return commercial.Item{}, err
	}
	if t.State.Closed() {
		return commercial.Item{}, errcode.New(errcode.TenderClosed, "")
	}
	return cur, nil
}

// lockedItem takes the Tender lock, then the item's, in the order every writer of the Tender's chain follows (§10.2 rule 1).
func (s *Compliance) lockedItem(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (lifecycle.Tender, commercial.Item, error) {
	locked, err := s.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return locked, commercial.Item{}, err
	}
	if locked.State.Closed() {
		return locked, commercial.Item{}, errcode.New(errcode.TenderClosed, "")
	}
	row, err := s.d.Store.GetForUpdate(ctx, tenantID, tenderID, itemID)
	return locked, row, missing(err)
}

// guard refuses an item in the wrong state, then a stale record version.
func guard(it commercial.Item, version int64, wantWithdrawn bool) error {
	if it.Withdrawn() != wantWithdrawn {
		return errcode.New(errcode.ComplianceItemStateInvalid, "")
	}
	if it.RecordVersion != version {
		return staleVersion(it.RecordVersion)
	}
	return nil
}

func staleVersion(current int64) error {
	return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current)
}

// conflicting maps a write that matched no row to the answer of a stale record version. current is the version of the
// row the caller holds locked.
func conflicting(err error, current int64) error {
	if errors.Is(err, commercial.ErrNotFound) {
		return staleVersion(current)
	}
	return err
}

func missing(err error) error {
	if errors.Is(err, commercial.ErrNotFound) {
		return errcode.New(errcode.ComplianceItemNotFound, "")
	}
	return err
}

// validate refuses the item's field combinations, then any id it names that is not the Tender's (§7.6.10 steps 3 and 4).
func (s *Compliance) validate(ctx context.Context, it commercial.Item, packageID, sectionID, clarificationID *uuid.UUID) error {
	bad := it.Check()
	refs, err := s.d.Store.References(ctx, it.TenantID, it.TenderID, packageID, sectionID, clarificationID)
	if err != nil {
		return err
	}
	for _, r := range []struct {
		ok    bool
		field string
		of    string
	}{
		{refs.Package, "package_id", "a Package"}, {refs.Section, "section_id", "a Section"},
		{refs.Clarification, "clarification_item_id", "a Clarification item"},
	} {
		if !r.ok {
			bad = append(bad, errcode.FieldError{Field: r.field, Message: "is not " + r.of + " of the Tender"})
		}
	}
	if len(bad) > 0 {
		return errcode.New(errcode.ComplianceFieldsInvalid, "").WithFields(bad...)
	}
	return nil
}

func (s *Compliance) seal(ctx context.Context, tenantID, rowID uuid.UUID, t commercial.Text) (string, error) {
	plain, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return s.d.Crypto.Encrypt(ctx, tenantID, commercial.TableComplianceItem, rowID, plain)
}

// open decrypts the text of a page of items in one call (§4.6.6).
func (s *Compliance) open(ctx context.Context, tenantID uuid.UUID, items []commercial.Item) error {
	if len(items) == 0 {
		return nil
	}
	protected := make([]port.Protected, len(items))
	for i, it := range items {
		protected[i] = port.Protected{Table: commercial.TableComplianceItem, RowID: it.ID, Ciphertext: it.Protected}
	}
	plain, err := s.d.Crypto.Decrypt(ctx, tenantID, protected)
	if err != nil {
		return err
	}
	for i := range items {
		if err := json.Unmarshal(plain[i], &items[i].Text); err != nil {
			return err
		}
	}
	return nil
}

// read reads one item with its text; another Tender's item answers COMPLIANCE_ITEM_NOT_FOUND.
func (s *Compliance) read(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (commercial.Item, error) {
	it, err := s.d.Store.Get(ctx, tenantID, tenderID, itemID)
	if err != nil {
		return it, missing(err)
	}
	one := []commercial.Item{it}
	if err := s.open(ctx, tenantID, one); err != nil {
		return it, err
	}
	return one[0], nil
}

// reread reads an item after its write, with the text the write left it.
func (s *Compliance) reread(ctx context.Context, tenantID, tenderID, itemID uuid.UUID, text commercial.Text) (commercial.Item, error) {
	it, err := s.d.Store.Get(ctx, tenantID, tenderID, itemID)
	it.Text = text
	return it, missing(err)
}

// recompute asks for a new Risk Profile version after the write committed. A failure leaves the Tender to the risk
// reconciler (§7.4.20 steps 4 and 13).
func (s *Compliance) recompute(ctx context.Context, tenantID, tenderID uuid.UUID) {
	if s.d.Risk == nil {
		return
	}
	if err := s.d.Risk.Recompute(ctx, tenantID, tenderID); err != nil && s.d.Log != nil {
		s.d.Log.Warn("risk profile recompute after a compliance write failed", map[string]any{"tender_id": tenderID, "error": err.Error()})
	}
}
