package commercial

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type InvitationDeps struct {
	Tx        port.Transactor
	Store     portcomm.InvitationStore
	Packages  portproc.PackageStore
	Documents portcomm.OfferDocuments
	Tenders   portlc.TenderAccess
	SysDepts  port.SystemDepartments
	Evidence  port.EvidenceLog
	Writes    *write.Runner
}

// Invitations keeps the bidder lists of a Tender's Packages and a vendor's invitation history (§7.6.2).
type Invitations struct {
	d     InvitationDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewInvitations(d InvitationDeps) *Invitations {
	return &Invitations{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// StatusChange is a status route request (§5.2.6.1.5).
type StatusChange struct {
	To              commercial.InvitationStatus
	WithdrawnReason *string
	DocumentID      *uuid.UUID
}

const resultInvitation = "invitation"

// List reads a page of one Package round's bidder list, the current round by default, and reports whether more follow.
func (s *Invitations) List(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, f portcomm.InvitationFilter) (
	[]commercial.Invitation, bool, error,
) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	p, err := s.d.Packages.Get(ctx, id.TenantID, tenderID, packageID)
	if err != nil {
		return nil, false, packageMissing(err)
	}
	if f.Round == 0 {
		f.Round = p.Round
	}
	limit := f.Limit
	f.Limit++
	page, err := s.d.Store.ListInvitations(ctx, id.TenantID, tenderID, packageID, f)
	if err != nil {
		return nil, false, err
	}
	more := len(page) > limit
	if more {
		page = page[:limit]
	}
	return page, more, nil
}

// Create adds a vendor to the bidder list of the Package's current round. A repeated key answers the first invitation.
func (s *Invitations) Create(ctx context.Context, id identity.Identity, key *write.Key, tenderID, packageID, vendorID uuid.UUID) (
	commercial.Invitation, bool, error,
) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return commercial.Invitation{}, false, err
		}
		if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
			return commercial.Invitation{}, false, err
		}
		got, err := s.d.Store.GetInvitation(ctx, id.TenantID, tenderID, packageID, res.ID)
		return got, true, invitationMissing(err)
	}
	if err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Invitation{}, false, err
	}
	if _, err := s.invitable(ctx, id.TenantID, tenderID, packageID, false); err != nil {
		return commercial.Invitation{}, false, err
	}
	vendor, err := s.d.Store.Vendor(ctx, id.TenantID, vendorID)
	switch {
	case errors.Is(err, commercial.ErrNotFound):
		return commercial.Invitation{}, false, errcode.New(errcode.VendorNotFound, "")
	case err != nil:
		return commercial.Invitation{}, false, err
	case vendor.Archived:
		return commercial.Invitation{}, false, errcode.New(errcode.VendorArchived, "")
	}
	invitationID := s.newID()
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		if err := s.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		p, err := s.invitable(ctx, id.TenantID, tenderID, packageID, true)
		if err != nil {
			return idempotency.Result{}, err
		}
		err = s.d.Store.InsertInvitation(ctx, invitationID, id.TenantID, packageID, vendorID, p.Round)
		if errors.Is(err, commercial.ErrDuplicateInvitation) {
			return idempotency.Result{}, errcode.New(errcode.DuplicateInvitation, "")
		}
		if err != nil {
			return idempotency.Result{}, err
		}
		inv := commercial.Invitation{ID: invitationID, PackageID: packageID, VendorID: vendorID, Round: p.Round}
		if err := s.append(ctx, id, tenderID, commercial.EntryInvitationMoved, commercial.MovedFacts(inv, "", commercial.InvitationInvited)); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 201, Type: resultInvitation, ID: invitationID}, nil
	})
	if err != nil {
		return commercial.Invitation{}, false, err
	}
	got, err := s.d.Store.GetInvitation(ctx, id.TenantID, tenderID, packageID, res.ID)
	return got, replayed, err
}

// invitable reads the Package, locked when asked, and refuses one that takes no new invitation (§7.6.2 step 3).
func (s *Invitations) invitable(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, lock bool) (procurement.Package, error) {
	read := s.d.Packages.Get
	if lock {
		read = s.d.Packages.GetForUpdate
	}
	p, err := read(ctx, tenantID, tenderID, packageID)
	if err != nil {
		return p, packageMissing(err)
	}
	if p.State != procurement.PackageDrafting && p.State != procurement.PackageIssued {
		return p, errcode.New(errcode.PackageStateInvalid, "").With("state", string(p.State))
	}
	return p, nil
}

// Remove deletes a bidder list entry before the Package is issued (§7.6.2 step 6).
func (s *Invitations) Remove(ctx context.Context, id identity.Identity, tenderID, packageID, invitationID uuid.UUID) error {
	if err := s.writable(ctx, id, tenderID); err != nil {
		return err
	}
	return s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if _, _, err := s.lockInvitation(ctx, id.TenantID, tenderID, packageID, invitationID); err != nil {
			return err
		}
		if err := s.d.Store.DeleteInvitation(ctx, id.TenantID, invitationID); errors.Is(err, commercial.ErrNotFound) {
			return errcode.New(errcode.InvitationNotRemovable, "")
		} else if err != nil {
			return err
		}
		return nil
	})
}

// SetOffer enters the vendor's offer amount and currency (§7.6.2 step 8).
func (s *Invitations) SetOffer(ctx context.Context, id identity.Identity, tenderID, packageID, invitationID uuid.UUID, version int64,
	amount, currency string,
) (commercial.Invitation, error) {
	if err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Invitation{}, err
	}
	if !commercial.PositiveMoney(amount) || !commercial.ValidCurrency(currency) {
		return commercial.Invitation{}, errcode.New(errcode.OfferAmountInvalid, "")
	}
	err := s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		inv, p, err := s.lockInvitation(ctx, id.TenantID, tenderID, packageID, invitationID)
		if err != nil {
			return err
		}
		switch {
		case inv.SelectedAt != nil:
			return errcode.New(errcode.InvitationSelected, "")
		case inv.Round != p.Round || !commercial.OfferEditable(inv.Status):
			return errcode.New(errcode.InvitationStateInvalid, "").With("status", string(inv.Status))
		case inv.RecordVersion != version:
			return staleInvitation(inv.RecordVersion)
		}
		return s.d.Store.SetInvitationOffer(ctx, id.TenantID, invitationID, version, amount, currency)
	})
	if err != nil {
		return commercial.Invitation{}, err
	}
	return s.d.Store.GetInvitation(ctx, id.TenantID, tenderID, packageID, invitationID)
}

// SetStatus moves an invitation as the status route allows (§7.6.2 steps 9 to 14).
func (s *Invitations) SetStatus(ctx context.Context, id identity.Identity, tenderID, packageID, invitationID uuid.UUID, version int64,
	c StatusChange,
) (commercial.Invitation, error) {
	if err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Invitation{}, err
	}
	var received *time.Time
	if c.To == commercial.InvitationOfferReceived {
		at, err := s.offerReceived(ctx, id.TenantID, tenderID, packageID, invitationID, c.DocumentID)
		if err != nil {
			return commercial.Invitation{}, err
		}
		received = &at
	}
	err := s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		inv, p, err := s.lockInvitation(ctx, id.TenantID, tenderID, packageID, invitationID)
		if err != nil {
			return err
		}
		switch {
		case inv.Round != p.Round:
			return errcode.New(errcode.InvitationStateInvalid, "").With("status", string(inv.Status))
		case inv.SelectedAt != nil:
			return errcode.New(errcode.InvitationSelected, "")
		case !commercial.UserMove(inv.Status, c.To), commercial.NeedsIssue(c.To) && inv.IssuedSubmissionID == nil:
			return errcode.New(errcode.InvitationStateInvalid, "").With("status", string(inv.Status))
		case inv.RecordVersion != version:
			return staleInvitation(inv.RecordVersion)
		}
		if received != nil {
			if err := s.d.Documents.LockCitable(ctx, id.TenantID, []uuid.UUID{*c.DocumentID}); err != nil {
				return err
			}
		}
		to := c.To
		if received != nil && p.OfferDueAt != nil && received.After(*p.OfferDueAt) {
			to = commercial.InvitationLate
		}
		if err := s.d.Store.SetInvitationStatus(ctx, id.TenantID, invitationID, version, to, c.WithdrawnReason); err != nil {
			return err
		}
		if err := s.append(ctx, id, tenderID, commercial.EntryInvitationMoved, commercial.MovedFacts(inv, inv.Status, to)); err != nil {
			return err
		}
		if to == commercial.InvitationWithdrawn {
			return s.append(ctx, id, tenderID, commercial.EntryInvitationWithdrawn, commercial.WithdrawnFacts(inv, *c.WithdrawnReason))
		}
		return nil
	})
	if err != nil {
		return commercial.Invitation{}, err
	}
	return s.d.Store.GetInvitation(ctx, id.TenantID, tenderID, packageID, invitationID)
}

// offerReceived reads the offer document a move to offer_received carries; it names the invitation's Package and vendor,
// otherwise DOCUMENT_REFERENCE_INVALID (§7.6.2 step 11). It returns the document's received time.
func (s *Invitations) offerReceived(ctx context.Context, tenantID, tenderID, packageID, invitationID uuid.UUID, documentID *uuid.UUID) (
	time.Time, error,
) {
	inv, err := s.d.Store.GetInvitation(ctx, tenantID, tenderID, packageID, invitationID)
	if err != nil {
		return time.Time{}, invitationMissing(err)
	}
	invalid := errcode.New(errcode.DocumentReferenceInvalid, "").WithFields(errcode.FieldError{
		Field: "document_version_id", Message: "is not an offer document of the invitation's Package and vendor",
	})
	if documentID == nil {
		return time.Time{}, invalid
	}
	doc, err := s.d.Documents.Get(ctx, tenantID, *documentID)
	if err != nil {
		if errors.Is(err, documents.ErrNotFound) {
			return time.Time{}, invalid
		}
		return time.Time{}, err
	}
	if doc.DeletedAt != nil || doc.PurgedAt != nil || doc.PackageID == nil || *doc.PackageID != packageID || doc.VendorID == nil ||
		*doc.VendorID != inv.VendorID {
		return time.Time{}, invalid
	}
	return doc.ReceivedAt, documents.Citable(doc)
}

// lockInvitation locks the open Tender, the Package and the invitation, in that order (§10.2). An invitation of another
// Package, or a Package of another Tender, answers INVITATION_NOT_FOUND.
func (s *Invitations) lockInvitation(ctx context.Context, tenantID, tenderID, packageID, invitationID uuid.UUID) (
	commercial.Invitation, procurement.Package, error,
) {
	if err := s.lockOpen(ctx, tenantID, tenderID); err != nil {
		return commercial.Invitation{}, procurement.Package{}, err
	}
	p, err := s.d.Packages.GetForUpdate(ctx, tenantID, tenderID, packageID)
	if err != nil {
		return commercial.Invitation{}, p, invitationMissing(err)
	}
	inv, err := s.d.Store.LockInvitation(ctx, tenantID, invitationID)
	if err != nil {
		return inv, p, invitationMissing(err)
	}
	if inv.PackageID != packageID {
		return inv, p, errcode.New(errcode.InvitationNotFound, "")
	}
	return inv, p, nil
}

// History reads a page of a vendor's invitations across Tenders, newest first, without the restricted Tenders the caller
// holds no grant on. next is the cursor of the following page, nil on the last.
func (s *Invitations) History(ctx context.Context, id identity.Identity, vendorID uuid.UUID, after *uuid.UUID, limit int) (
	[]commercial.HistoryItem, *uuid.UUID, error,
) {
	if err := s.historyCaller(ctx, id); err != nil {
		return nil, nil, err
	}
	if _, err := s.d.Store.Vendor(ctx, id.TenantID, vendorID); errors.Is(err, commercial.ErrNotFound) {
		return nil, nil, errcode.New(errcode.VendorNotFound, "")
	} else if err != nil {
		return nil, nil, err
	}
	page, err := s.d.Store.VendorHistory(ctx, id.TenantID, vendorID, after, limit+1)
	if err != nil {
		return nil, nil, err
	}
	var next *uuid.UUID
	if len(page) > limit {
		page = page[:limit]
		next = &page[limit-1].InvitationID
	}
	var restricted []uuid.UUID
	for _, it := range page {
		if it.TenderRestricted && !slices.Contains(restricted, it.TenderID) {
			restricted = append(restricted, it.TenderID)
		}
	}
	if len(restricted) == 0 {
		return page, next, nil
	}
	visible, err := s.d.Tenders.VisibleRestricted(ctx, id, restricted)
	if err != nil {
		return nil, nil, err
	}
	shown := page[:0]
	for _, it := range page {
		if !it.TenderRestricted || visible[it.TenderID] {
			shown = append(shown, it)
		}
	}
	return shown, next, nil
}

// historyCaller admits a Procurement user, a Tender/BD user or a Tender Admin (§5.2.6.1.6).
func (s *Invitations) historyCaller(ctx context.Context, id identity.Identity) error {
	sys, err := s.d.SysDepts.Resolve(ctx, id.TenantID)
	if err != nil {
		return err
	}
	if sys.IsProcurement(id) {
		return nil
	}
	return s.d.Tenders.RequireTenderBDOrAdmin(ctx, id)
}

// writable admits a Procurement user with edit standing on a Tender that is not closed (§7.6.2 step 1).
func (s *Invitations) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID) error {
	sys, err := s.d.SysDepts.Resolve(ctx, id.TenantID)
	if err != nil {
		return err
	}
	if !sys.IsProcurement(id) {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return err
	}
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

func (s *Invitations) lockOpen(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	locked, err := s.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	if locked.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

func (s *Invitations) append(ctx context.Context, id identity.Identity, tenderID uuid.UUID, entry string, facts map[string]any) error {
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: entry,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	return err
}

func staleInvitation(current int64) error {
	return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", current)
}

func packageMissing(err error) error {
	if errors.Is(err, procurement.ErrNotFound) {
		return errcode.New(errcode.PackageNotFound, "")
	}
	return err
}

func invitationMissing(err error) error {
	if errors.Is(err, procurement.ErrNotFound) || errors.Is(err, commercial.ErrNotFound) {
		return errcode.New(errcode.InvitationNotFound, "")
	}
	return err
}
