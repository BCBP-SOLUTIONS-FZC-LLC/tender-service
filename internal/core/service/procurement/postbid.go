package procurement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultPostBidItem = "post_bid_item"

type PostBidDeps struct {
	Tx       port.Transactor
	Store    portproc.PostBidStore
	Tenders  portlc.TenderAccess
	Crypto   port.Encrypter
	Evidence port.EvidenceLog
	Writes   *write.Runner
}

// PostBids records, changes and reads the post-bid register of a Tender (§7.5.9).
type PostBids struct {
	d     PostBidDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewPostBids(d PostBidDeps) *PostBids {
	return &PostBids{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// List reads a page of the Tender's items in the order recorded and reports whether more follow.
func (s *PostBids) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portproc.PostBidFilter) ([]procurement.PostBidItem, bool, error) {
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

func (s *PostBids) Get(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (procurement.PostBidItem, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return procurement.PostBidItem{}, err
	}
	return s.read(ctx, id.TenantID, tenderID, itemID)
}

// Create records an item. A repeated key answers the first item before any check.
func (s *PostBids) Create(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in procurement.NewPostBidItem) (
	procurement.PostBidItem, bool, error,
) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return procurement.PostBidItem{}, false, err
		}
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	t, err := s.writable(ctx, id, tenderID)
	if err != nil {
		return procurement.PostBidItem{}, false, err
	}
	if err := s.allowed(ctx, id.TenantID, t); err != nil {
		return procurement.PostBidItem{}, false, err
	}
	if !in.Kind.Valid() || in.Kind == procurement.PostBidCondition {
		// A condition item is opened by a favourable conditional award only (LLD §2.13.6 item 10).
		return procurement.PostBidItem{}, false, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "kind", Message: "is not a post-bid kind a person records"})
	}
	it := procurement.PostBidItem{
		TenantID: id.TenantID, TenderID: tenderID, Kind: in.Kind, ParentItemID: in.ParentItemID, SubmissionID: in.SubmissionID,
		OccurredOn: in.OccurredOn, RecordedBy: id.UserID, RecordedAt: s.now(), Text: in.Text,
	}
	if bad := it.Shape(); len(bad) > 0 {
		return procurement.PostBidItem{}, false, errcode.New(errcode.PostBidReferenceInvalid, "").WithFields(bad...)
	}
	var hash string
	if it.ID, it.Protected, hash, err = s.Seal(ctx, id.TenantID, it.Text); err != nil {
		return procurement.PostBidItem{}, false, err
	}
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.allowed(ctx, id.TenantID, locked); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.references(ctx, it, it.ParentItemID != nil, it.SubmissionID != nil); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.d.Store.Insert(ctx, it); err != nil {
			return idempotency.Result{}, err
		}
		if err := s.append(ctx, id.TenantID, tenderID, id.UserID, id.RequestID, it.ID, it.Kind, hash); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 201, Type: resultPostBidItem, ID: it.ID}, nil
	})
	if err != nil {
		return procurement.PostBidItem{}, false, err
	}
	if replayed {
		got, err := s.Get(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	got, err := s.reread(ctx, id.TenantID, tenderID, it.ID, it.Text)
	return got, false, err
}

// Update rewrites the text and the optional references of an item at the version it was read at (§7.5.9 step 7).
func (s *PostBids) Update(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, version int64, p procurement.PostBidPatch) (
	procurement.PostBidItem, error,
) {
	t, err := s.writable(ctx, id, tenderID)
	if err != nil {
		return procurement.PostBidItem{}, err
	}
	cur, err := s.read(ctx, id.TenantID, tenderID, itemID)
	if err != nil {
		return procurement.PostBidItem{}, err
	}
	if err := s.allowed(ctx, id.TenantID, t); err != nil {
		return procurement.PostBidItem{}, err
	}
	if cur.RecordVersion != version {
		return procurement.PostBidItem{}, staleVersion(cur.RecordVersion)
	}
	if !cur.Changed(p) {
		return cur, nil
	}
	merged := cur.Apply(p)
	if bad := merged.Shape(); len(bad) > 0 {
		return procurement.PostBidItem{}, errcode.New(errcode.PostBidReferenceInvalid, "").WithFields(bad...)
	}
	change := portproc.PostBidChange{ParentItemID: p.ParentItemID, SubmissionID: p.SubmissionID, OccurredOn: p.OccurredOn}
	if merged.Text != cur.Text {
		sealed, err := s.encrypt(ctx, id.TenantID, itemID, merged.Text)
		if err != nil {
			return procurement.PostBidItem{}, err
		}
		change.Protected = &sealed
	}
	err = s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		if err := s.allowed(ctx, id.TenantID, locked); err != nil {
			return err
		}
		row, err := s.d.Store.Get(ctx, id.TenantID, tenderID, itemID)
		if err != nil {
			return missingItem(err)
		}
		if row.RecordVersion != version {
			return staleVersion(row.RecordVersion)
		}
		if err := s.references(ctx, merged, cur.Changed(procurement.PostBidPatch{ParentItemID: p.ParentItemID}),
			cur.Changed(procurement.PostBidPatch{SubmissionID: p.SubmissionID})); err != nil {
			return err
		}
		if err := s.d.Store.Update(ctx, id.TenantID, itemID, version, change); errors.Is(err, procurement.ErrNotFound) {
			return staleVersion(row.RecordVersion)
		} else if err != nil {
			return err
		}
		return s.append(ctx, id.TenantID, tenderID, id.UserID, id.RequestID, itemID, cur.Kind, evidence.HashText(merged.Text))
	})
	if err != nil {
		return procurement.PostBidItem{}, err
	}
	return s.reread(ctx, id.TenantID, tenderID, itemID, merged.Text)
}

// Seal generates the id of a new item and encrypts its text under it. It runs before the transaction that calls
// RecordInTx, and hash is the SHA-256 of the text (§7.5.9 step 5).
func (s *PostBids) Seal(ctx context.Context, tenantID uuid.UUID, text string) (itemID uuid.UUID, protected, hash string, err error) {
	itemID = s.newID()
	protected, err = s.encrypt(ctx, tenantID, itemID, text)
	return itemID, protected, evidence.HashText(text), err
}

// RecordInTx inserts an item and appends PostBidItemRecorded in the caller's transaction, which holds the Tender's row
// lock. itemID, protected and hash come from Seal. The caller has checked the Tender's state and the references the
// item names; only the item's own shape is checked here (§7.5.9 steps 3 and 6).
func (s *PostBids) RecordInTx(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID, itemID uuid.UUID, kind string,
	parentItemID, submissionID *uuid.UUID, occurredOn *string, protected, hash string,
) error {
	it := procurement.PostBidItem{
		ID: itemID, TenantID: tenantID, TenderID: tenderID, Kind: procurement.PostBidKind(kind), ParentItemID: parentItemID,
		SubmissionID: submissionID, OccurredOn: occurredOn, RecordedBy: actor.SubjectID, RecordedAt: s.now(), Protected: protected,
	}
	bad := it.Shape()
	if !it.Kind.Valid() {
		bad = append(bad, errcode.FieldError{Field: "kind", Message: "is not a post-bid kind"})
	}
	if len(bad) > 0 {
		return errcode.New(errcode.PostBidReferenceInvalid, "").WithFields(bad...)
	}
	if err := s.d.Store.Insert(ctx, it); err != nil {
		return err
	}
	return s.appendAs(ctx, tenantID, tenderID, actor, traceID, itemID, it.Kind, hash)
}

// writable admits a Tender/BD user or a Tender Admin with edit standing (§7.5.9 step 1). The Tender's state is not
// asked: the register stays open after the Tender closes (§5.2.5.2.2).
func (s *PostBids) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return t, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		if err := s.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
			return t, err
		}
	}
	return t, nil
}

// allowed admits an Active Tender with a current main_offer record and a Tender that is Submitted, Won, Contracted or
// Lost (§7.5.9 step 2).
func (s *PostBids) allowed(ctx context.Context, tenantID uuid.UUID, t lifecycle.Tender) error {
	switch t.State {
	case lifecycle.StateSubmitted, lifecycle.StateWon, lifecycle.StateContracted, lifecycle.StateLost:
		return nil
	case lifecycle.StateActive:
		ok, err := s.d.Store.HasCurrentMainOffer(ctx, tenantID, t.ID)
		if err != nil || ok {
			return err
		}
	case lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.StateRejected, lifecycle.StateDeclined, lifecycle.StateLapsed,
		lifecycle.StateWithdrawn, lifecycle.StateOnHold:
	}
	return errcode.New(errcode.PostBidNotAllowedInState, "").With("state", string(t.State))
}

// references refuses a parent that is not a query of the Tender and a submission the kind does not accept: a concession
// names a current main_offer or revised_offer record, another kind a Submission record of the Tender (§7.5.9 steps 3
// and 4).
func (s *PostBids) references(ctx context.Context, it procurement.PostBidItem, parent, submission bool) error {
	var bad []errcode.FieldError
	if parent && it.ParentItemID != nil {
		p, err := s.d.Store.Get(ctx, it.TenantID, it.TenderID, *it.ParentItemID)
		if err != nil && !errors.Is(err, procurement.ErrNotFound) {
			return err
		}
		// An answer replies to a query; another kind is a follow-up of any item of the Tender (LLD §7.5.9 step 3,
		// post_bid_item.parent_item_id).
		switch {
		case err != nil:
			bad = append(bad, errcode.FieldError{Field: "parent_item_id", Message: "is not an item of the Tender"})
		case it.Kind == procurement.PostBidAnswer && p.Kind != procurement.PostBidQuery:
			bad = append(bad, errcode.FieldError{Field: "parent_item_id", Message: "is not a query of the Tender"})
		default:
			loops, err := s.follows(ctx, it, p)
			if err != nil {
				return err
			}
			if loops {
				bad = append(bad, errcode.FieldError{Field: "parent_item_id", Message: "is the item itself or follows it"})
			}
		}
	}
	if submission && it.SubmissionID != nil {
		var ok bool
		var err error
		if it.Kind == procurement.PostBidConcession {
			ok, err = s.d.Store.CurrentOffer(ctx, it.TenantID, it.TenderID, *it.SubmissionID)
		} else {
			ok, err = s.d.Store.SubmissionOfTender(ctx, it.TenantID, it.TenderID, *it.SubmissionID)
		}
		if err != nil {
			return err
		}
		if !ok {
			msg := "is not a Submission record of the Tender"
			if it.Kind == procurement.PostBidConcession {
				msg = "is not a current main offer or revised offer record of the Tender"
			}
			bad = append(bad, errcode.FieldError{Field: "submission_id", Message: msg})
		}
	}
	if len(bad) > 0 {
		return errcode.New(errcode.PostBidReferenceInvalid, "").WithFields(bad...)
	}
	return nil
}

// follows reports whether it is p or one of p's parents. It reads one item per step up the chain, and each item once,
// under the Tender's lock that every change of a parent holds.
func (s *PostBids) follows(ctx context.Context, it, p procurement.PostBidItem) (bool, error) {
	seen := map[uuid.UUID]bool{}
	for {
		if p.ID == it.ID {
			return true, nil
		}
		seen[p.ID] = true
		if p.ParentItemID == nil || seen[*p.ParentItemID] {
			return false, nil
		}
		next, err := s.d.Store.Get(ctx, it.TenantID, it.TenderID, *p.ParentItemID)
		if errors.Is(err, procurement.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		p = next
	}
}

func (s *PostBids) encrypt(ctx context.Context, tenantID, itemID uuid.UUID, text string) (string, error) {
	return s.d.Crypto.Encrypt(ctx, tenantID, procurement.TablePostBidItem, itemID, []byte(text))
}

// open decrypts the text of a page of items in one call (§4.5.4).
func (s *PostBids) open(ctx context.Context, tenantID uuid.UUID, items []procurement.PostBidItem) error {
	if len(items) == 0 {
		return nil
	}
	protected := make([]port.Protected, len(items))
	for i, it := range items {
		protected[i] = port.Protected{Table: procurement.TablePostBidItem, RowID: it.ID, Ciphertext: it.Protected}
	}
	plain, err := s.d.Crypto.Decrypt(ctx, tenantID, protected)
	if err != nil {
		return err
	}
	if len(plain) != len(items) {
		return fmt.Errorf("post-bid register: %d texts decrypted for %d items", len(plain), len(items))
	}
	for i := range items {
		// A text an erasure replaced reads as empty (§3.10).
		if lifecycle.IsTombstone(plain[i]) {
			items[i].Text = ""
			continue
		}
		items[i].Text = string(plain[i])
	}
	return nil
}

// read reads one item with its text; another Tender's item answers POST_BID_ITEM_NOT_FOUND.
func (s *PostBids) read(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (procurement.PostBidItem, error) {
	it, err := s.d.Store.Get(ctx, tenantID, tenderID, itemID)
	if err != nil {
		return it, missingItem(err)
	}
	one := []procurement.PostBidItem{it}
	if err := s.open(ctx, tenantID, one); err != nil {
		return it, err
	}
	return one[0], nil
}

// reread reads an item after its write, with the text the write left it.
func (s *PostBids) reread(ctx context.Context, tenantID, tenderID, itemID uuid.UUID, text string) (procurement.PostBidItem, error) {
	it, err := s.d.Store.Get(ctx, tenantID, tenderID, itemID)
	it.Text = text
	return it, missingItem(err)
}

func (s *PostBids) append(ctx context.Context, tenantID, tenderID, userID uuid.UUID, traceID string, itemID uuid.UUID, kind procurement.PostBidKind,
	hash string,
) error {
	return s.appendAs(ctx, tenantID, tenderID, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: userID}, traceID, itemID, kind, hash)
}

func (s *PostBids) appendAs(ctx context.Context, tenantID, tenderID uuid.UUID, actor evidence.Actor, traceID string, itemID uuid.UUID,
	kind procurement.PostBidKind, hash string,
) error {
	_, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: procurement.EntryPostBidItemRecorded,
		Actor: actor, Payload: procurement.RecordedFacts(itemID, kind, hash), TraceID: traceID,
	})
	return err
}

func missingItem(err error) error {
	if errors.Is(err, procurement.ErrNotFound) {
		return errcode.New(errcode.PostBidItemNotFound, "")
	}
	return err
}
