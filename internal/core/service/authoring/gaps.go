package authoring

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultGap = "gap"

// Gap resolution actions (§7.3.20 steps 6 to 8).
const (
	ActionSupplied   = "supplied"
	ActionAwaiting   = "awaiting_external_input"
	ActionNotInScope = "not_in_scope"
	ActionAccepted   = "accepted"
	ActionReopen     = "reopen"
)

// sealedGap is a gap id and its protected value encrypted under that id, made before the transaction.
type sealedGap struct {
	id        uuid.UUID
	protected string
}

func (a *Authoring) sealGap(ctx context.Context, tenantID uuid.UUID, text authoring.GapText) (sealedGap, error) {
	id := a.newID()
	protected, err := a.encryptGap(ctx, tenantID, id, text)
	return sealedGap{id: id, protected: protected}, err
}

func (a *Authoring) encryptGap(ctx context.Context, tenantID, gapID uuid.UUID, text authoring.GapText) (string, error) {
	b, err := json.Marshal(text)
	if err != nil {
		return "", err
	}
	return a.d.Crypto.Encrypt(ctx, tenantID, tableGap, gapID, b)
}

// raiseGap inserts an open gap unless one is open for the same source, subject and Section, appends GapOpened and
// enqueues TenderGapRaised, inside the caller's transaction (§7.3.20 steps 1 to 3).
func (a *Authoring) raiseGap(ctx context.Context, id identity.Identity, tenderID uuid.UUID, deliverableID *uuid.UUID, g authoring.NewGap) error {
	_, err := a.d.Store.OpenGap(ctx, id.TenantID, tenderID, g.Source, g.SubjectKey, g.SectionID)
	if err == nil || !errors.Is(err, authoring.ErrNotFound) {
		return err
	}
	row, err := a.d.Store.InsertGap(ctx, authoring.Gap{
		ID: g.ID, TenantID: id.TenantID, TenderID: tenderID, Source: g.Source, SubjectKey: g.SubjectKey, SectionID: g.SectionID,
		Protected: g.Protected,
	})
	if err != nil {
		return err
	}
	if _, err := a.append(ctx, id, tenderID, authoring.EntryGapOpened, map[string]any{
		"gap_id": row.ID, "source": string(row.Source), "subject_key": authoring.OptString(row.SubjectKey), "section_id": optID(row.SectionID),
	}); err != nil {
		return err
	}
	return a.enqueue(ctx, id.TenantID, tenderID, authoring.EventGapRaised, map[string]any{
		"tender_id": tenderID, "gap_id": row.ID, "source": string(row.Source), "subject_key": row.SubjectKey,
		"section_id": optID(row.SectionID), "deliverable_id": optID(deliverableID), "occurred_at": a.at(),
	})
}

// staleGap is the conflict of a write that matched no row: it names the version the gap holds now (§10.3).
func (a *Authoring) staleGap(ctx context.Context, g authoring.Gap) error {
	now, err := a.d.Store.Gap(ctx, g.TenantID, g.TenderID, g.ID)
	if err != nil {
		return err
	}
	return staleAt(now.RecordVersion)
}

// closeReExtracted closes a gap whose term is now present, with no closing person (§7.3.20 step 11).
func (a *Authoring) closeReExtracted(ctx context.Context, id identity.Identity, g authoring.Gap) error {
	return a.closeGap(ctx, id, g, authoring.ResolutionReExtracted, nil, nil, nil)
}

// closeGap closes a gap with its resolution, appends GapClosed and enqueues TenderGapAccepted for accepted or
// TenderGapResolved for the others (§7.3.20 step 10).
func (a *Authoring) closeGap(ctx context.Context, id identity.Identity, g authoring.Gap, res authoring.GapResolution, by *uuid.UUID,
	protected, assumptionHash *string,
) error {
	closed, err := a.d.Store.CloseGap(ctx, g, res, by, protected)
	if errors.Is(err, authoring.ErrNotFound) {
		return a.staleGap(ctx, g)
	}
	if err != nil {
		return err
	}
	if _, err := a.append(ctx, id, g.TenderID, authoring.EntryGapClosed, map[string]any{
		"gap_id": closed.ID, "resolution": string(res), "closed_by": optID(by), "assumption_hash": authoring.OptString(assumptionHash),
	}); err != nil {
		return err
	}
	payload := map[string]any{
		"tender_id": g.TenderID, "gap_id": closed.ID, "source": string(closed.Source), "subject_key": closed.SubjectKey,
		"section_id": optID(closed.SectionID), "occurred_at": a.at(),
	}
	if res == authoring.ResolutionAccepted {
		payload["accepted_by"], payload["assumption_hash"] = optID(by), *assumptionHash
		return a.enqueue(ctx, id.TenantID, g.TenderID, authoring.EventGapAccepted, payload)
	}
	payload["resolution"], payload["closed_by"] = string(res), optID(by)
	return a.enqueue(ctx, id.TenantID, g.TenderID, authoring.EventGapResolved, payload)
}

// reevaluate closes, as re-extracted, each of the gaps whose term is now present (§7.3.20 step 11): a required document
// whose role has a live version, and a key information field the documents module reports present.
func (a *Authoring) reevaluate(ctx context.Context, id identity.Identity, tenderID uuid.UUID, gaps []authoring.Gap) error {
	if len(gaps) == 0 {
		return nil
	}
	present, err := a.presentRoles(ctx, id.TenantID, tenderID, gaps)
	if err != nil {
		return err
	}
	if a.d.Terms != nil {
		keys, err := a.d.Terms.Present(ctx, id.TenantID, tenderID, gaps)
		if err != nil {
			return err
		}
		present = append(present, keys...)
	}
	for _, g := range gaps {
		if slices.Contains(present, g.ID) {
			if err := a.closeReExtracted(ctx, id, g); err != nil {
				return err
			}
		}
	}
	return nil
}

// GapView is a gap with its decrypted description and assumption.
type GapView struct {
	authoring.Gap
	authoring.GapText
}

type GapPage struct {
	Items []GapView
	Next  *uuid.UUID
}

// Gaps lists a Tender's gaps (§5.2.3, listGaps).
func (a *Authoring) Gaps(ctx context.Context, id identity.Identity, tenderID uuid.UUID, f portauth.GapFilter) (GapPage, error) {
	if _, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return GapPage{}, err
	}
	limit := f.Limit
	f.Limit++
	rows, err := a.d.Store.Gaps(ctx, id.TenantID, tenderID, f)
	if err != nil {
		return GapPage{}, err
	}
	var page GapPage
	if len(rows) > limit {
		rows = rows[:limit]
		page.Next = &rows[limit-1].ID
	}
	page.Items, err = a.gapViews(ctx, id.TenantID, rows)
	return page, err
}

func (a *Authoring) gapViews(ctx context.Context, tenantID uuid.UUID, rows []authoring.Gap) ([]GapView, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	items := make([]port.Protected, len(rows))
	for i, g := range rows {
		items[i] = port.Protected{Table: tableGap, RowID: g.ID, Ciphertext: g.Protected}
	}
	plain, err := a.d.Crypto.Decrypt(ctx, tenantID, items)
	if err != nil {
		return nil, err
	}
	out := make([]GapView, len(rows))
	for i, g := range rows {
		out[i] = GapView{Gap: g}
		if err := json.Unmarshal(plain[i], &out[i].GapText); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *Authoring) gapView(ctx context.Context, tenantID, tenderID, gapID uuid.UUID) (GapView, error) {
	g, err := a.d.Store.Gap(ctx, tenantID, tenderID, gapID)
	if errors.Is(err, authoring.ErrNotFound) {
		return GapView{}, errcode.New(errcode.GapNotFound, "")
	}
	if err != nil {
		return GapView{}, err
	}
	views, err := a.gapViews(ctx, tenantID, []authoring.Gap{g})
	if err != nil {
		return GapView{}, err
	}
	return views[0], nil
}

// GapResolution is a person's resolution of a gap.
type GapResolution struct {
	Action        string
	RecordVersion int64
	Assumption    *string
	Value         *string
	Note          *string
	ItemID        *uuid.UUID
}

// ResolveGap applies a person's resolution of a gap (§7.3.20 steps 6 to 10).
func (a *Authoring) ResolveGap(ctx context.Context, id identity.Identity, key *write.Key, tenderID, gapID uuid.UUID, in GapResolution) (GapView, error) {
	if _, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		if err != nil {
			return GapView{}, err
		}
		return a.gapView(ctx, id.TenantID, tenderID, gapID)
	}
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return GapView{}, err
	}
	if err := open(t); err != nil {
		return GapView{}, err
	}
	cur, err := a.gapView(ctx, id.TenantID, tenderID, gapID)
	if err != nil {
		return GapView{}, err
	}
	if err := a.mayResolve(ctx, id, tenderID, in); err != nil {
		return GapView{}, err
	}
	if err := resolvable(cur.Gap, in.Action); err != nil {
		return GapView{}, err
	}
	g := cur.Gap
	g.RecordVersion = in.RecordVersion
	var protected, assumptionHash *string
	if in.Action == ActionAccepted || in.Note != nil {
		text := cur.GapText
		if in.Action == ActionAccepted {
			text.Assumption = in.Assumption
			sum := sha256.Sum256([]byte(*in.Assumption))
			h := hex.EncodeToString(sum[:])
			assumptionHash = &h
		}
		if in.Note != nil {
			text.Note = in.Note
		}
		sealed, err := a.encryptGap(ctx, id.TenantID, g.ID, text)
		if err != nil {
			return GapView{}, err
		}
		protected = &sealed
	}
	if in.ItemID != nil {
		if _, err := a.d.Store.Clarification(ctx, id.TenantID, tenderID, *in.ItemID); errors.Is(err, authoring.ErrNotFound) {
			return GapView{}, errcode.New(errcode.ClarificationNotFound, "")
		} else if err != nil {
			return GapView{}, err
		}
	}
	settle := func() error {
		apply, err := a.supply(ctx, id, tenderID, g, in)
		if err != nil {
			return err
		}
		_, _, err = a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
			if err := a.lockOpen(ctx, id.TenantID, tenderID); err != nil {
				return idempotency.Result{}, err
			}
			if apply != nil {
				if err := apply(ctx); err != nil {
					return idempotency.Result{}, err
				}
			}
			return idempotency.Result{Status: 200, Type: resultGap, ID: gapID}, a.resolve(ctx, id, g, in, protected, assumptionHash)
		})
		return err
	}
	err = settle()
	// An extraction finished between the value's preparation and the transaction: it is prepared again on the newer version.
	if e, ok := errcode.As(err); ok && e.Code == errcode.KeyVersionSuperseded {
		err = settle()
	}
	if err != nil {
		return GapView{}, err
	}
	return a.gapView(ctx, id.TenantID, tenderID, gapID)
}

func (a *Authoring) resolve(ctx context.Context, id identity.Identity, g authoring.Gap, in GapResolution, protected, assumptionHash *string) error {
	by := id.UserID
	switch in.Action {
	case ActionAwaiting, ActionReopen:
		var after authoring.Gap
		var err error
		if in.Action == ActionAwaiting {
			after, err = a.d.Store.AwaitGap(ctx, g, in.ItemID)
		} else {
			after, err = a.d.Store.ReopenGap(ctx, g)
		}
		switch {
		case errors.Is(err, authoring.ErrItemLinked):
			return errcode.New(errcode.GapStateConflict, "the Register item serves another gap")
		case errors.Is(err, authoring.ErrNotFound):
			return a.staleGap(ctx, g)
		case err != nil:
			return err
		}
		_, err = a.append(ctx, id, g.TenderID, authoring.EntryGapMoved, authoring.GapMovedFacts(g, after, &by))
		return err
	case ActionAccepted:
		return a.closeGap(ctx, id, g, authoring.ResolutionAccepted, &by, protected, assumptionHash)
	default:
		return a.closeGap(ctx, id, g, authoring.GapResolution(in.Action), &by, protected, nil)
	}
}

// mayResolve checks the caller's standing for the action: supplied and not in scope need a member of a working
// department, accepted a reviewer there or a Tender Admin, and the moves to and from Awaiting external input either
// (§7.3.20 steps 6 to 8).
func (a *Authoring) mayResolve(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in GapResolution) error {
	working, err := a.d.Tenders.WorkingDepartments(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	level := identity.LevelNone
	for _, d := range working {
		level = max(level, id.LevelIn(d))
	}
	admin := id.HasRole(identity.RoleTenderAdmin)
	allowed := false
	switch in.Action {
	case ActionSupplied, ActionNotInScope:
		allowed = level > identity.LevelNone
	case ActionAccepted:
		allowed = level >= identity.LevelReviewer || admin
	case ActionAwaiting, ActionReopen:
		allowed = level > identity.LevelNone || admin
	}
	if !allowed {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	if in.Action == ActionAccepted && (in.Assumption == nil || strings.TrimSpace(*in.Assumption) == "") {
		return errcode.New(errcode.GapAssumptionRequired, "")
	}
	return nil
}

// resolvable refuses every action on a closed gap, the wait on a gap that is not Open, and the reopen of one that is
// not waiting (§7.3.20 steps 8 and 9).
func resolvable(g authoring.Gap, action string) error {
	conflict := errcode.New(errcode.GapStateConflict, "")
	switch {
	case g.State == authoring.GapClosed:
		return conflict
	case action == ActionAwaiting && g.State != authoring.GapOpen:
		return conflict
	case action == ActionReopen && g.State != authoring.GapAwaiting:
		return conflict
	}
	return nil
}

// supply prepares the corrected value of a key information field for the gap transaction (§7.3.20 step 6).
func (a *Authoring) supply(ctx context.Context, id identity.Identity, tenderID uuid.UUID, g authoring.Gap, in GapResolution) (func(context.Context) error, error) {
	if in.Action != ActionSupplied || g.Source != authoring.GapKeyInformationField {
		return nil, nil
	}
	if in.Value == nil || strings.TrimSpace(*in.Value) == "" {
		return nil, errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "value", Message: "is required to supply a key information field"})
	}
	return a.d.Keys.Supply(ctx, id, tenderID, *g.SubjectKey, *in.Value)
}

func optID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}
