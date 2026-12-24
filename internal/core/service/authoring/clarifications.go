package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	tableClarification  = "clarification_item"
	resultClarification = "clarification"
)

// ClarificationView is a Register item with its decrypted question, response and acceptance note, and, when read
// alone, the chain of follow-ups it belongs to.
type ClarificationView struct {
	authoring.Clarification
	authoring.ClarificationText
	Chain []authoring.ChainLink
}

type ClarificationPage struct {
	Items []ClarificationView
	Next  *uuid.UUID
}

// insider is a member of a working department or a Tender Admin, who alone reads confidential items (§7.3.21
// step 15).
func (a *Authoring) insider(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (bool, error) {
	working, err := a.d.Tenders.WorkingDepartments(ctx, id.TenantID, tenderID)
	if err != nil {
		return false, err
	}
	member := slices.ContainsFunc(working, func(d uuid.UUID) bool { return id.LevelIn(d) != identity.LevelNone })
	return member || id.HasRole(identity.RoleTenderAdmin), nil
}

// Clarifications lists a Tender's Register (§7.3.21 steps 13 and 15).
func (a *Authoring) Clarifications(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portauth.ClarificationFilter) (ClarificationPage, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return ClarificationPage{}, err
	}
	in, err := a.insider(ctx, id, tenderID)
	if err != nil {
		return ClarificationPage{}, err
	}
	f.HideConfidential = !in
	limit := f.Limit
	f.Limit++
	rows, err := a.d.Store.Clarifications(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return ClarificationPage{}, err
	}
	var page ClarificationPage
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = &rows[limit-1].ID
	}
	page.Items, err = a.clarificationViews(ctx, id.TenantID, rows)
	return page, err
}

// Clarification reads one item with its chain. A confidential item is not found for an outsider.
func (a *Authoring) Clarification(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (ClarificationView, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return ClarificationView{}, err
	}
	c, err := a.item(ctx, id, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, err
	}
	return a.clarificationView(ctx, id, c)
}

func (a *Authoring) item(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	c, err := a.d.Store.Clarification(ctx, id.TenantID, tenderID, itemID)
	if errors.Is(err, authoring.ErrNotFound) {
		return c, errcode.New(errcode.ClarificationNotFound, "")
	}
	if err != nil || !c.Confidential {
		return c, err
	}
	in, err := a.insider(ctx, id, tenderID)
	if err == nil && !in {
		err = errcode.New(errcode.ClarificationNotFound, "")
	}
	return c, err
}

// authorOf is the creating user of a Register item, kept so an erasure and a subject access export find the person's
// text (§19.4 step 3, §19.5 step 4). A caller that is no user leaves it nil.
func authorOf(id identity.Identity) *uuid.UUID {
	if id.UserID == uuid.Nil {
		return nil
	}
	return &id.UserID
}

func (a *Authoring) clarificationView(ctx context.Context, id identity.Identity, c authoring.Clarification) (ClarificationView, error) {
	views, err := a.clarificationViews(ctx, c.TenantID, []authoring.Clarification{c})
	if err != nil {
		return ClarificationView{}, err
	}
	chain, err := a.d.Store.ClarificationChain(ctx, c.TenantID, c.ID)
	if err != nil {
		return ClarificationView{}, err
	}
	// The chain lists by the Register list's rule (§7.3.21 step 15).
	if slices.ContainsFunc(chain, confidentialLink) {
		in, err := a.insider(ctx, id, c.TenderID)
		if err != nil {
			return ClarificationView{}, err
		}
		if !in {
			chain = slices.DeleteFunc(chain, confidentialLink)
		}
	}
	views[0].Chain = chain
	return views[0], nil
}

func confidentialLink(l authoring.ChainLink) bool { return l.Confidential }

func (a *Authoring) clarificationViews(ctx context.Context, tenantID uuid.UUID, rows []authoring.Clarification) ([]ClarificationView, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	items := make([]port.Protected, len(rows))
	for i, c := range rows {
		items[i] = port.Protected{Table: tableClarification, RowID: c.ID, Ciphertext: c.Protected}
	}
	plain, err := a.d.Crypto.Decrypt(ctx, tenantID, items)
	if err != nil {
		return nil, err
	}
	out := make([]ClarificationView, len(rows))
	for i, c := range rows {
		out[i] = ClarificationView{Clarification: c}
		if err := json.Unmarshal(plain[i], &out[i].ClarificationText); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *Authoring) sealClarification(ctx context.Context, tenantID, itemID uuid.UUID, text authoring.ClarificationText) (string, error) {
	b, err := json.Marshal(text)
	if err != nil {
		return "", err
	}
	return a.d.Crypto.Encrypt(ctx, tenantID, tableClarification, itemID, b)
}

// replayItem answers a completed key with the item it names, read as the caller stands now.
func (a *Authoring) replayItem(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID) (ClarificationView, bool, error) {
	res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key)
	if !done || err != nil {
		return ClarificationView{}, done, err
	}
	if err := a.replayVisible(ctx, id, tenderID); err != nil {
		return ClarificationView{}, true, err
	}
	c, err := a.item(ctx, id, tenderID, res.ID)
	if err != nil {
		return ClarificationView{}, true, err
	}
	v, err := a.clarificationView(ctx, id, c)
	return v, true, err
}

// replayVisible refuses a replay to a caller who no longer has the Tender at view level. The route's not-found answer
// names nothing of the stored result; the closed, role and state checks stay skipped (§10.3 rule 8).
func (a *Authoring) replayVisible(ctx context.Context, id identity.Identity, tenderID uuid.UUID) error {
	_, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false)
	return err
}

// storedItem reads the item a completed key names. A request that lost a race on its key answers with it.
func (a *Authoring) storedItem(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (ClarificationView, error) {
	c, err := a.d.Store.Clarification(ctx, id.TenantID, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, err
	}
	return a.clarificationView(ctx, id, c)
}

// writableTender loads the Tender for a Register write at edit level. A write refuses a closed Tender with open
// after its role check, so a caller without the role learns nothing of the Tender's state.
func (a *Authoring) writableTender(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	return a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
}

// NewClarification is a company question or a recorded counterparty clarification or bulletin.
type NewClarification struct {
	Counterparty    bool
	Question        string
	DepartmentID    *uuid.UUID
	PackageID       *uuid.UUID
	VendorID        *uuid.UUID
	StageID         *uuid.UUID
	SourceVersionID *uuid.UUID
	Confidential    bool
	Reference       *string
	Round           *int
}

// CreateClarification inserts a company question in Drafted or records a counterparty item in Issued (§7.3.21
// steps 1 to 4).
func (a *Authoring) CreateClarification(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in NewClarification) (ClarificationView, error) {
	if v, done, err := a.replayItem(ctx, id, key, tenderID); done || err != nil {
		return v, err
	}
	t, err := a.writableTender(ctx, id, tenderID)
	if err != nil {
		return ClarificationView{}, err
	}
	if in.Counterparty == (in.DepartmentID != nil) {
		return ClarificationView{}, errcode.New(errcode.ClarificationDirectionInvalid, "")
	}
	var working []uuid.UUID
	if in.Counterparty {
		err = a.d.Tenders.RequireTenderBDOrAdmin(ctx, id)
	} else {
		working, err = a.workingMember(ctx, id, tenderID)
	}
	if err == nil {
		err = open(t)
	}
	if err == nil && !in.Counterparty && (!slices.Contains(working, *in.DepartmentID) || id.LevelIn(*in.DepartmentID) == identity.LevelNone) {
		err = errcode.New(errcode.DepartmentNotWorking, "")
	}
	if err != nil {
		return ClarificationView{}, err
	}
	if err := a.counterparty(ctx, id.TenantID, tenderID, in.PackageID, in.VendorID); err != nil {
		return ClarificationView{}, err
	}
	var source *uuid.UUID
	if in.Counterparty {
		source = in.SourceVersionID
	}
	if err := a.links(ctx, id.TenantID, tenderID, in.StageID, source); err != nil {
		return ClarificationView{}, err
	}
	round, err := a.round(ctx, id.TenantID, tenderID, in.PackageID, in.Round)
	if err != nil {
		return ClarificationView{}, err
	}
	c := authoring.Clarification{
		ID: a.newID(), TenantID: id.TenantID, TenderID: tenderID, StageID: in.StageID, PackageID: in.PackageID, VendorID: in.VendorID,
		FromCounterparty: in.Counterparty, RaisedByDepartmentID: in.DepartmentID, Round: round, State: authoring.ClarificationDrafted,
		Reference: in.Reference, Confidential: in.Confidential, AuthoredBySubjectID: authorOf(id),
	}
	if in.Counterparty {
		now := a.now()
		c.State, c.IssuedAt, c.SourceDocumentVersionID = authoring.ClarificationIssued, &now, in.SourceVersionID
	}
	if c.Protected, err = a.sealClarification(ctx, id.TenantID, c.ID, authoring.ClarificationText{Question: in.Question}); err != nil {
		return ClarificationView{}, err
	}
	var holders []uuid.UUID
	if in.Counterparty {
		holders = a.d.Tenders.Holders(ctx, t, id.UserID)
	}
	var out authoring.Clarification
	done, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		if err = a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		if source != nil {
			if err = a.d.Citations.LockCitable(ctx, id.TenantID, []uuid.UUID{*source}); err != nil {
				return idempotency.Result{}, err
			}
		}
		if out, err = a.d.Store.InsertClarification(ctx, c); err != nil {
			return idempotency.Result{}, err
		}
		if _, err = a.append(ctx, id, tenderID, authoring.EntryClarification, authoring.ClarificationFacts(out, nil, id.UserID)); err != nil {
			return idempotency.Result{}, err
		}
		if in.Counterparty {
			var to []map[string]any
			if to, err = a.audience(ctx, t, holders); err == nil {
				err = a.enqueue(ctx, id.TenantID, tenderID, authoring.EventClarificationIssued, a.issuedEvent(out, to))
			}
		}
		return idempotency.Result{Status: 201, Type: resultClarification, ID: c.ID}, err
	})
	if err != nil {
		return ClarificationView{}, err
	}
	if replayed {
		return a.storedItem(ctx, id, tenderID, done.ID)
	}
	return a.clarificationView(ctx, id, out)
}

// workingMember reads the Tender's working departments and requires the caller to hold a level in one of them, as a
// new question needs (§7.3.21 step 1).
func (a *Authoring) workingMember(ctx context.Context, id identity.Identity, tenderID uuid.UUID) ([]uuid.UUID, error) {
	working, err := a.d.Tenders.WorkingDepartments(ctx, id.TenantID, tenderID)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(working, func(d uuid.UUID) bool { return id.LevelIn(d) != identity.LevelNone }) {
		return nil, errcode.New(errcode.RoleInsufficient, "")
	}
	return working, nil
}

// raisingDepartment requires a working department of the Tender for a follow-up (§7.3.21 step 12).
func (a *Authoring) raisingDepartment(ctx context.Context, id identity.Identity, tenderID, dept uuid.UUID) error {
	working, err := a.d.Tenders.WorkingDepartments(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	if !slices.Contains(working, dept) {
		return errcode.New(errcode.DepartmentNotWorking, "")
	}
	return nil
}

// counterparty checks that a named Package is the Tender's and a named vendor is known, and that a vendor item names
// its Package (§7.3.21 step 2).
func (a *Authoring) counterparty(ctx context.Context, tenantID, tenderID uuid.UUID, packageID, vendorID *uuid.UUID) error {
	if vendorID != nil && packageID == nil {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "package_id", Message: "is required with vendor_id"})
	}
	if packageID != nil {
		ok, err := a.d.Store.PackageOfTender(ctx, tenantID, tenderID, *packageID)
		if err != nil {
			return err
		}
		if !ok {
			return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "package_id", Message: "is not a Package of the Tender"})
		}
	}
	if vendorID != nil {
		ok, err := a.d.Store.VendorExists(ctx, tenantID, *vendorID)
		if err != nil {
			return err
		}
		if !ok {
			return errcode.New(errcode.VendorNotFound, "")
		}
	}
	return nil
}

// links checks that a named Stage and a named source document version belong to the Tender (§7.3.21 step 2).
func (a *Authoring) links(ctx context.Context, tenantID, tenderID uuid.UUID, stageID, versionID *uuid.UUID) error {
	if stageID != nil {
		ok, err := a.d.Store.StageOfTender(ctx, tenantID, tenderID, *stageID)
		if err != nil {
			return err
		}
		if !ok {
			return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "stage_id", Message: "is not a Stage of the Tender"})
		}
	}
	if versionID != nil {
		ok, err := a.d.Store.DocumentVersionOfTender(ctx, tenantID, tenderID, *versionID)
		if err != nil {
			return err
		}
		if !ok {
			return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "source_document_version_id", Message: "is not a document version of the Tender"})
		}
		return a.d.Citations.CheckCitable(ctx, tenantID, []uuid.UUID{*versionID})
	}
	return nil
}

// round is the requested round, or one more than the highest round of the client's items or of the Package's items
// (§7.3.21 step 1).
func (a *Authoring) round(ctx context.Context, tenantID, tenderID uuid.UUID, packageID *uuid.UUID, requested *int) (int, error) {
	if requested != nil {
		return *requested, nil
	}
	n, err := a.d.Store.MaxClarificationRound(ctx, tenantID, tenderID, packageID)
	if err == nil && n >= math.MaxInt32 {
		err = errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "round", Message: "no round follows 2147483647"})
	}
	return n + 1, err
}

// ClarificationPatch edits a Drafted item or assesses an Issued or Responded one. A nil field is unchanged.
type ClarificationPatch struct {
	RecordVersion int64
	Question      *string
	PackageID     *uuid.UUID
	VendorID      *uuid.UUID
	StageID       *uuid.UUID
	Confidential  *bool
	Reference     *string
	Impact        *string
}

// PatchClarification edits a Drafted item, which needs a member of the raising department or a Tender Admin, or
// assesses an Issued or Responded item, which needs a Tender/BD user or a Tender Admin (§7.3.21 step 5).
func (a *Authoring) PatchClarification(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, p ClarificationPatch) (ClarificationView, error) {
	t, err := a.writableTender(ctx, id, tenderID)
	if err != nil {
		return ClarificationView{}, err
	}
	cur, err := a.item(ctx, id, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, err
	}
	switch cur.State {
	case authoring.ClarificationDrafted:
		err = a.raiser(id, cur)
	case authoring.ClarificationIssued, authoring.ClarificationResponded:
		err = a.d.Tenders.RequireTenderBDOrAdmin(ctx, id)
	case authoring.ClarificationAccepted, authoring.ClarificationFollowedUp:
		// The state conflict below answers an item in these states.
	}
	if err == nil {
		err = open(t)
	}
	if err != nil {
		return ClarificationView{}, err
	}
	views, err := a.clarificationViews(ctx, id.TenantID, []authoring.Clarification{cur})
	if err != nil {
		return ClarificationView{}, err
	}
	text := views[0].ClarificationText
	next := cur
	next.RecordVersion = p.RecordVersion
	conflict := errcode.New(errcode.ClarificationStateConflict, "")
	var write func(context.Context, authoring.Clarification) (authoring.Clarification, error)
	switch cur.State {
	case authoring.ClarificationDrafted:
		if p.Impact != nil {
			return ClarificationView{}, conflict
		}
		next.PackageID, next.VendorID, next.StageID = or(p.PackageID, cur.PackageID), or(p.VendorID, cur.VendorID), or(p.StageID, cur.StageID)
		if p.Confidential != nil {
			next.Confidential = *p.Confidential
		}
		if p.Question != nil {
			text.Question = *p.Question
		}
		if err := a.counterparty(ctx, id.TenantID, tenderID, next.PackageID, next.VendorID); err != nil {
			return ClarificationView{}, err
		}
		if err := a.links(ctx, id.TenantID, tenderID, p.StageID, nil); err != nil {
			return ClarificationView{}, err
		}
		write = a.d.Store.EditClarification
	case authoring.ClarificationIssued, authoring.ClarificationResponded:
		if p.Question != nil || p.PackageID != nil || p.VendorID != nil || p.StageID != nil || p.Confidential != nil {
			return ClarificationView{}, conflict
		}
		next.Impact = or(p.Impact, cur.Impact)
		write = a.d.Store.AssessClarification
	case authoring.ClarificationAccepted, authoring.ClarificationFollowedUp:
		return ClarificationView{}, conflict
	}
	next.Reference = or(p.Reference, cur.Reference)
	if next.Protected, err = a.sealClarification(ctx, id.TenantID, cur.ID, text); err != nil {
		return ClarificationView{}, err
	}
	var out authoring.Clarification
	err = a.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return err
		}
		var err error
		out, err = write(ctx, next)
		if errors.Is(err, authoring.ErrNotFound) {
			return a.staleItem(ctx, next)
		}
		return err
	})
	if err != nil {
		return ClarificationView{}, err
	}
	return a.clarificationView(ctx, id, out)
}

// raiser is a member of the item's raising department or a Tender Admin (§7.3.21 step 5).
func (a *Authoring) raiser(id identity.Identity, c authoring.Clarification) error {
	if id.HasRole(identity.RoleTenderAdmin) || (c.RaisedByDepartmentID != nil && id.LevelIn(*c.RaisedByDepartmentID) != identity.LevelNone) {
		return nil
	}
	return errcode.New(errcode.RoleInsufficient, "")
}

func or[T any](v, fallback *T) *T {
	if v != nil {
		return v
	}
	return fallback
}

// DiscardClarification deletes a Drafted item that continues no earlier item, where its record version matches. A
// gap that waited on it returns to Open with GapMoved. The discard writes no entry (§7.3.21 step 6, §7.3.20 step 13).
func (a *Authoring) DiscardClarification(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID, recordVersion int64) error {
	t, err := a.writableTender(ctx, id, tenderID)
	if err != nil {
		return err
	}
	c, err := a.item(ctx, id, tenderID, itemID)
	if err != nil {
		return err
	}
	if err := a.raiser(id, c); err != nil {
		return err
	}
	if err := open(t); err != nil {
		return err
	}
	if c.State != authoring.ClarificationDrafted || c.ParentItemID != nil {
		return errcode.New(errcode.ClarificationNotDiscardable, "")
	}
	c.RecordVersion = recordVersion
	return a.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return err
		}
		waiting, err := a.d.Store.AwaitingGapsOfItem(ctx, id.TenantID, itemID)
		if err != nil {
			return err
		}
		reopened, err := a.d.Store.ClearGapLinks(ctx, id.TenantID, itemID)
		if err != nil {
			return err
		}
		for _, after := range reopened {
			i := slices.IndexFunc(waiting, func(g authoring.Gap) bool { return g.ID == after.ID })
			if _, err := a.append(ctx, id, tenderID, authoring.EntryGapMoved, authoring.GapMovedFacts(waiting[i], after, &id.UserID)); err != nil {
				return err
			}
		}
		deleted, err := a.d.Store.DeleteClarification(ctx, c)
		switch {
		case errors.Is(err, authoring.ErrReferenced):
			return errcode.New(errcode.ClarificationNotDiscardable, "")
		case err != nil:
			return err
		case !deleted:
			return a.staleItem(ctx, c)
		}
		return nil
	})
}

// staleItem is the conflict of a write that matched no row: it names the version the item holds now (§10.3).
func (a *Authoring) staleItem(ctx context.Context, c authoring.Clarification) error {
	now, err := a.d.Store.Clarification(ctx, c.TenantID, c.TenderID, c.ID)
	if errors.Is(err, authoring.ErrNotFound) {
		return errcode.New(errcode.ClarificationNotFound, "")
	}
	if err != nil {
		return err
	}
	return staleAt(now.RecordVersion)
}

// IssueClarification issues a Drafted company question in a recorded Submission of kind clarification of the same
// Tender (§7.3.21 steps 7 and 8).
func (a *Authoring) IssueClarification(ctx context.Context, id identity.Identity, key *write.Key, tenderID, itemID, submissionID uuid.UUID, recordVersion int64) (ClarificationView, error) {
	if v, done, err := a.replayItem(ctx, id, key, tenderID); done || err != nil {
		return v, err
	}
	t, err := a.writableTender(ctx, id, tenderID)
	if err != nil {
		return ClarificationView{}, err
	}
	if err := a.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return ClarificationView{}, err
	}
	if err := open(t); err != nil {
		return ClarificationView{}, err
	}
	c, err := a.item(ctx, id, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, err
	}
	r, err := a.d.Store.SubmissionRecord(ctx, id.TenantID, submissionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return ClarificationView{}, errcode.New(errcode.SubmissionNotFound, "")
	}
	if err != nil {
		return ClarificationView{}, err
	}
	if r.Kind != authoring.SubmissionClarification || r.TenderID != tenderID {
		return ClarificationView{}, errcode.New(errcode.SubmissionRecordMismatch, "")
	}
	if c.State != authoring.ClarificationDrafted {
		return ClarificationView{}, errcode.New(errcode.ClarificationStateConflict, "")
	}
	c.RecordVersion = recordVersion
	holders := a.d.Tenders.Holders(ctx, t, id.UserID)
	var out authoring.Clarification
	done, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		if err = a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return idempotency.Result{}, err
		}
		out, err = a.IssueItem(ctx, id, t, holders, c, r)
		return idempotency.Result{Status: 200, Type: resultClarification, ID: itemID}, err
	})
	if err != nil {
		return ClarificationView{}, err
	}
	if replayed {
		return a.storedItem(ctx, id, tenderID, done.ID)
	}
	return a.clarificationView(ctx, id, out)
}

// IssueItem moves a Drafted item to Issued in the caller's transaction, naming the record that issued it and marking
// it late after the Tender's clarification deadline. The sealing module's submission route issues a round through it
// (§7.3.21 steps 8 and 9).
func (a *Authoring) IssueItem(ctx context.Context, id identity.Identity, t lifecycle.Tender, holders []uuid.UUID, c authoring.Clarification, r authoring.SubmissionRecord) (authoring.Clarification, error) {
	late := t.ClarificationDeadline != nil && r.SentAt.After(*t.ClarificationDeadline)
	out, err := a.d.Store.IssueClarification(ctx, c, r.ID, r.SentAt, late)
	if errors.Is(err, authoring.ErrNotFound) {
		return out, a.staleItem(ctx, c)
	}
	if err != nil {
		return out, err
	}
	from := authoring.ClarificationDrafted
	if _, err := a.append(ctx, id, t.ID, authoring.EntryClarification, authoring.ClarificationFacts(out, &from, id.UserID)); err != nil {
		return out, err
	}
	to, err := a.audience(ctx, t, holders)
	if err != nil {
		return out, err
	}
	return out, a.enqueue(ctx, id.TenantID, t.ID, authoring.EventClarificationIssued, a.issuedEvent(out, to))
}

// audience lists who a clarification event tells: the Tender's working departments on an ordinary Tender, the grant
// holders read before the transaction on a restricted one (§6.2.3.1).
func (a *Authoring) audience(ctx context.Context, t lifecycle.Tender, holders []uuid.UUID) ([]map[string]any, error) {
	var working []uuid.UUID
	if !t.Restricted {
		var err error
		if working, err = a.d.Tenders.WorkingDepartments(ctx, t.TenantID, t.ID); err != nil {
			return nil, err
		}
	}
	return lifecycle.Recipients(t.Restricted, working, holders), nil
}

func (a *Authoring) issuedEvent(c authoring.Clarification, recipients []map[string]any) map[string]any {
	direction := "company"
	if c.FromCounterparty {
		direction = "counterparty"
	}
	return map[string]any{
		"tender_id": c.TenderID, "clarification_id": c.ID, "round": c.Round, "direction": direction, "package_id": optID(c.PackageID),
		"vendor_id": optID(c.VendorID), "submission_id": optID(c.IssuedInSubmissionID), "late": c.Late, "confidential": c.Confidential,
		"occurred_at": a.at(), "recipients": recipients,
	}
}

// ClarificationResponse is the counterparty's answer to an issued company question.
type ClarificationResponse struct {
	Response      string
	RespondedAt   *time.Time
	Impact        *string
	RecordVersion int64
}

// RespondClarification records the answer to an Issued company question, then re-evaluates the gaps that wait on
// it, in one transaction (§7.3.21 step 10).
func (a *Authoring) RespondClarification(ctx context.Context, id identity.Identity, key *write.Key, tenderID, itemID uuid.UUID, in ClarificationResponse) (ClarificationView, error) {
	if v, done, err := a.replayItem(ctx, id, key, tenderID); done || err != nil {
		return v, err
	}
	t, cur, text, err := a.registerTargetOf(ctx, id, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, err
	}
	if cur.State != authoring.ClarificationIssued || cur.FromCounterparty {
		return ClarificationView{}, errcode.New(errcode.ClarificationStateConflict, "")
	}
	holders := a.d.Tenders.Holders(ctx, t, id.UserID)
	text.Response = &in.Response
	next := cur
	next.RecordVersion, next.Impact = in.RecordVersion, or(in.Impact, cur.Impact)
	if next.Protected, err = a.sealClarification(ctx, id.TenantID, cur.ID, text); err != nil {
		return ClarificationView{}, err
	}
	at := a.now()
	if in.RespondedAt != nil {
		at = *in.RespondedAt
	}
	var out authoring.Clarification
	done, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		res := idempotency.Result{Status: 200, Type: resultClarification, ID: itemID}
		var err error
		if err = a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return res, err
		}
		if out, err = a.d.Store.RespondClarification(ctx, next, at); errors.Is(err, authoring.ErrNotFound) {
			return res, a.staleItem(ctx, next)
		} else if err != nil {
			return res, err
		}
		from := authoring.ClarificationIssued
		if _, err := a.append(ctx, id, tenderID, authoring.EntryClarification, authoring.ClarificationFacts(out, &from, id.UserID)); err != nil {
			return res, err
		}
		to, err := a.audience(ctx, t, holders)
		if err != nil {
			return res, err
		}
		if err := a.enqueue(ctx, id.TenantID, tenderID, authoring.EventClarificationAnswered, map[string]any{
			"tender_id": tenderID, "clarification_id": out.ID, "round": out.Round, "package_id": optID(out.PackageID),
			"vendor_id": optID(out.VendorID), "impact": authoring.OptString(out.Impact), "confidential": out.Confidential, "occurred_at": a.at(),
			"recipients": to,
		}); err != nil {
			return res, err
		}
		waiting, err := a.d.Store.AwaitingGapsOfItem(ctx, id.TenantID, itemID)
		if err != nil {
			return res, err
		}
		return res, a.reevaluate(ctx, id, tenderID, waiting)
	})
	if err != nil {
		return ClarificationView{}, err
	}
	if replayed {
		return a.storedItem(ctx, id, tenderID, done.ID)
	}
	return a.clarificationView(ctx, id, out)
}

// registerTarget loads an item for a Tender/BD write with its decrypted text.
func (a *Authoring) registerTarget(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (authoring.Clarification, authoring.ClarificationText, error) {
	_, c, text, err := a.registerTargetOf(ctx, id, tenderID, itemID)
	return c, text, err
}

// registerTargetOf is registerTarget that also returns the Tender it loaded.
func (a *Authoring) registerTargetOf(ctx context.Context, id identity.Identity, tenderID, itemID uuid.UUID) (lifecycle.Tender, authoring.Clarification, authoring.ClarificationText, error) {
	t, err := a.writableTender(ctx, id, tenderID)
	if err != nil {
		return t, authoring.Clarification{}, authoring.ClarificationText{}, err
	}
	if err := a.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return t, authoring.Clarification{}, authoring.ClarificationText{}, err
	}
	if err := open(t); err != nil {
		return t, authoring.Clarification{}, authoring.ClarificationText{}, err
	}
	c, err := a.item(ctx, id, tenderID, itemID)
	if err != nil {
		return t, c, authoring.ClarificationText{}, err
	}
	views, err := a.clarificationViews(ctx, id.TenantID, []authoring.Clarification{c})
	if err != nil {
		return t, c, authoring.ClarificationText{}, err
	}
	return t, c, views[0].ClarificationText, nil
}

// AcceptClarification accepts a Responded company item or an Issued counterparty item (§7.3.21 step 11).
func (a *Authoring) AcceptClarification(ctx context.Context, id identity.Identity, key *write.Key, tenderID, itemID uuid.UUID, note *string, recordVersion int64) (ClarificationView, error) {
	if v, done, err := a.replayItem(ctx, id, key, tenderID); done || err != nil {
		return v, err
	}
	cur, text, err := a.registerTarget(ctx, id, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, err
	}
	acceptable := cur.State == authoring.ClarificationResponded && !cur.FromCounterparty || cur.State == authoring.ClarificationIssued && cur.FromCounterparty
	if !acceptable {
		return ClarificationView{}, errcode.New(errcode.ClarificationStateConflict, "")
	}
	text.AcceptanceNote = or(note, text.AcceptanceNote)
	next := cur
	next.RecordVersion = recordVersion
	if next.Protected, err = a.sealClarification(ctx, id.TenantID, cur.ID, text); err != nil {
		return ClarificationView{}, err
	}
	var out authoring.Clarification
	done, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		res := idempotency.Result{Status: 200, Type: resultClarification, ID: itemID}
		var err error
		if err = a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return res, err
		}
		if out, err = a.d.Store.AcceptClarification(ctx, next); errors.Is(err, authoring.ErrNotFound) {
			return res, a.staleItem(ctx, next)
		} else if err != nil {
			return res, err
		}
		_, err = a.append(ctx, id, tenderID, authoring.EntryClarification, authoring.ClarificationFacts(out, &cur.State, id.UserID))
		return res, err
	})
	if err != nil {
		return ClarificationView{}, err
	}
	if replayed {
		return a.storedItem(ctx, id, tenderID, done.ID)
	}
	return a.clarificationView(ctx, id, out)
}

// FollowUp is the next question on a Responded company item.
type FollowUp struct {
	Question      string
	DepartmentID  uuid.UUID
	Confidential  *bool
	RecordVersion int64
}

// FollowUpClarification moves a Responded company item to Followed up and inserts its follow-up in Drafted, with the
// next round, the same counterparty and the earlier item as parent, in one transaction (§7.3.21 step 12).
func (a *Authoring) FollowUpClarification(ctx context.Context, id identity.Identity, key *write.Key, tenderID, itemID uuid.UUID, in FollowUp) (ClarificationView, ClarificationView, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		for _, named := range []uuid.UUID{itemID, res.ID} {
			if err == nil {
				_, err = a.item(ctx, id, tenderID, named)
			}
		}
		if err != nil {
			return ClarificationView{}, ClarificationView{}, err
		}
		return a.followUpPair(ctx, id, tenderID, itemID, res.ID)
	}
	cur, _, err := a.registerTarget(ctx, id, tenderID, itemID)
	if err != nil {
		return ClarificationView{}, ClarificationView{}, err
	}
	if cur.State != authoring.ClarificationResponded || cur.FromCounterparty {
		return ClarificationView{}, ClarificationView{}, errcode.New(errcode.ClarificationStateConflict, "")
	}
	if err := a.raisingDepartment(ctx, id, tenderID, in.DepartmentID); err != nil {
		return ClarificationView{}, ClarificationView{}, err
	}
	round, err := a.round(ctx, id.TenantID, tenderID, cur.PackageID, nil)
	if err != nil {
		return ClarificationView{}, ClarificationView{}, err
	}
	next := authoring.Clarification{
		ID: a.newID(), TenantID: id.TenantID, TenderID: tenderID, StageID: cur.StageID, PackageID: cur.PackageID, VendorID: cur.VendorID,
		RaisedByDepartmentID: &in.DepartmentID, Round: round, ParentItemID: &cur.ID, State: authoring.ClarificationDrafted,
		Confidential: cur.Confidential, AuthoredBySubjectID: authorOf(id),
	}
	if in.Confidential != nil {
		next.Confidential = *in.Confidential
	}
	if next.Protected, err = a.sealClarification(ctx, id.TenantID, next.ID, authoring.ClarificationText{Question: in.Question}); err != nil {
		return ClarificationView{}, ClarificationView{}, err
	}
	prev := cur
	prev.RecordVersion = in.RecordVersion
	done, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		res := idempotency.Result{Status: 201, Type: resultClarification, ID: next.ID}
		if err := a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
			return res, err
		}
		moved, err := a.d.Store.FollowUpClarification(ctx, prev)
		if errors.Is(err, authoring.ErrNotFound) {
			return res, a.staleItem(ctx, prev)
		} else if err != nil {
			return res, err
		}
		from := authoring.ClarificationResponded
		if _, err := a.append(ctx, id, tenderID, authoring.EntryClarification, authoring.ClarificationFacts(moved, &from, id.UserID)); err != nil {
			return res, err
		}
		inserted, err := a.d.Store.InsertClarification(ctx, next)
		if err != nil {
			return res, err
		}
		_, err = a.append(ctx, id, tenderID, authoring.EntryClarification, authoring.ClarificationFacts(inserted, nil, id.UserID))
		return res, err
	})
	if err != nil {
		return ClarificationView{}, ClarificationView{}, err
	}
	if replayed {
		return a.followUpPair(ctx, id, tenderID, itemID, done.ID)
	}
	return a.followUpPair(ctx, id, tenderID, itemID, next.ID)
}

func (a *Authoring) followUpPair(ctx context.Context, id identity.Identity, tenderID, prevID, nextID uuid.UUID) (ClarificationView, ClarificationView, error) {
	var views [2]ClarificationView
	for i, itemID := range []uuid.UUID{prevID, nextID} {
		c, err := a.d.Store.Clarification(ctx, id.TenantID, tenderID, itemID)
		if err != nil {
			return ClarificationView{}, ClarificationView{}, err
		}
		if views[i], err = a.clarificationView(ctx, id, c); err != nil {
			return ClarificationView{}, ClarificationView{}, err
		}
	}
	return views[0], views[1], nil
}
