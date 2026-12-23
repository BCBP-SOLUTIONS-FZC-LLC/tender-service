package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	// ResultLibraryPromotion is the result type of a promotion's idempotency row, which the approval reconciler's sweep
	// reads (§8.6).
	ResultLibraryPromotion = "library_promotion"
	// pendingTable binds the stored request to the idempotency row.
	pendingTable = "idempotency_key"
	// MaxPromotionText is the longest text of a library item (§5.2.3.2.10).
	MaxPromotionText = 50000
)

var _ port.StaleRepair = (*Authoring)(nil)

// PromotionRequest is the body of the promotion route. Text replaces the content on a closed restricted Tender.
type PromotionRequest struct {
	Title              string
	OwningDepartmentID uuid.UUID
	ValidUntil         *string
	ReviewBy           *string
	Text               *string
}

// Promotion is the library item version a content version was promoted to.
type Promotion struct {
	ContentVersionID uuid.UUID
	portauth.PromotedItem
}

// promotionRequest is what the repair of a stale promotion needs, stored encrypted on the idempotency row (§7.6.9 step 7).
type promotionRequest struct {
	TenderID           uuid.UUID `json:"tender_id"`
	SectionID          uuid.UUID `json:"section_id"`
	Title              string    `json:"title"`
	OwningDepartmentID uuid.UUID `json:"owning_department_id"`
	ValidUntil         *string   `json:"valid_until,omitempty"`
	ReviewBy           *string   `json:"review_by,omitempty"`
	UserID             uuid.UUID `json:"user_id"`
	Text               *string   `json:"text,omitempty"`
}

// promotionKey derives the Company Records key from the content version, so one content version makes one item.
func promotionKey(contentVersionID uuid.UUID) string {
	return "library-promotion-" + contentVersionID.String()
}

// PromoteToLibrary promotes an approved content version to an approved answer of the content library. It reports true
// when it created the library item version and false for a content version already promoted (§7.6.9 items 4 to 9).
func (a *Authoring) PromoteToLibrary(ctx context.Context, id identity.Identity, key *write.Key, tenderID, sectionID, versionID uuid.UUID, req PromotionRequest) (Promotion, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return Promotion{}, false, err
		}
		if err := a.replayVisible(ctx, id, tenderID); err != nil {
			return Promotion{}, false, err
		}
		p, err := a.promoted(ctx, id.TenantID, tenderID, versionID)
		return p, res.Status == 201, err
	}
	tender, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false)
	if err != nil {
		return Promotion{}, false, err
	}
	s, err := a.d.Reads.Section(ctx, id.TenantID, tenderID, sectionID)
	if errors.Is(err, authoring.ErrNotFound) {
		return Promotion{}, false, errcode.New(errcode.SectionNotFound, "")
	}
	if err != nil {
		return Promotion{}, false, err
	}
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, tenderID, s.DeliverableID)
	if err != nil {
		return Promotion{}, false, err
	}
	admin := id.HasRole(identity.RoleTenderAdmin)
	if id.LevelIn(d.OwningDepartmentID) != identity.LevelApprover && !admin {
		return Promotion{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	// An approver files the library item only under a department they approve for (§7.6.9 step 4).
	if id.LevelIn(req.OwningDepartmentID) != identity.LevelApprover && !admin {
		return Promotion{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	cv, err := a.d.Reads.ContentVersion(ctx, id.TenantID, sectionID, versionID)
	if errors.Is(err, authoring.ErrNotFound) || (err == nil && cv.IsFile()) {
		return Promotion{}, false, errcode.New(errcode.ContentVersionNotFound, "")
	}
	if err != nil {
		return Promotion{}, false, err
	}
	if _, err := a.d.Promotions.PromotedItem(ctx, id.TenantID, tenderID, versionID); err == nil {
		return a.alreadyPromoted(ctx, id, key, tenderID, versionID)
	} else if !errors.Is(err, authoring.ErrNotFound) {
		return Promotion{}, false, err
	}
	if s.State != authoring.SectionApproved || s.CurrentContentVersionID == nil || *s.CurrentContentVersionID != versionID {
		return Promotion{}, false, errcode.New(errcode.ContentNotApproved, "")
	}
	if err := a.checkPromotionText(id, tender.Restricted, tender.TerminalAt != nil, req.Text); err != nil {
		return Promotion{}, false, err
	}
	if req.ValidUntil == nil && req.ReviewBy == nil {
		return Promotion{}, false, errcode.New(errcode.LibraryValidityRequired, "")
	}
	pending := promotionRequest{
		TenderID: tenderID, SectionID: sectionID, Title: req.Title, OwningDepartmentID: req.OwningDepartmentID,
		ValidUntil: req.ValidUntil, ReviewBy: req.ReviewBy, UserID: id.UserID, Text: req.Text,
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return Promotion{}, false, err
	}
	sealed, err := a.d.Crypto.Encrypt(ctx, id.TenantID, pendingTable, versionID, raw)
	if err != nil {
		return Promotion{}, false, err
	}
	var item portauth.LibraryItem
	res, _, err := a.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   a.d.Lease,
		Pending: &write.Pending{Type: ResultLibraryPromotion, ID: versionID, Protected: sealed},
		Call: func(ctx context.Context, _ bool) error {
			var err error
			item, err = a.createLibraryItem(ctx, id.TenantID, cv, pending)
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			return a.recordPromotion(ctx, id, pending, versionID, item)
		},
	})
	if err != nil {
		return Promotion{}, false, err
	}
	p, err := a.promoted(ctx, id.TenantID, tenderID, versionID)
	return p, res.Status == 201, err
}

// checkPromotionText applies the restriction rules: an open restricted Tender is refused, a closed one is promoted by a
// Tender Admin with the text the admin gives, and any other Tender takes no text (§7.6.9 step 5).
func (a *Authoring) checkPromotionText(id identity.Identity, restricted, closed bool, text *string) error {
	field := func(msg string) error {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "text", Message: msg})
	}
	switch {
	case restricted && !closed:
		return errcode.New(errcode.LibraryPromotionRestricted, "")
	case restricted && !id.HasRole(identity.RoleTenderAdmin):
		return errcode.New(errcode.RoleInsufficient, "")
	case restricted && text == nil:
		return field("is required to promote from a closed restricted Tender")
	case !restricted && text != nil:
		return field("is accepted only for a closed restricted Tender")
	}
	return nil
}

// alreadyPromoted answers 200 for a content version that has its entry, and completes the key with that answer, so the
// same key replays it.
func (a *Authoring) alreadyPromoted(ctx context.Context, id identity.Identity, key *write.Key, tenderID, versionID uuid.UUID) (Promotion, bool, error) {
	_, _, err := a.d.Writes.Local(ctx, id.TenantID, key, func(context.Context) (idempotency.Result, error) {
		return idempotency.Result{Status: 200, Type: ResultLibraryPromotion, ID: versionID}, nil
	})
	if err != nil {
		return Promotion{}, false, err
	}
	p, err := a.promoted(ctx, id.TenantID, tenderID, versionID)
	return p, false, err
}

func (a *Authoring) promoted(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (Promotion, error) {
	item, err := a.d.Promotions.PromotedItem(ctx, tenantID, tenderID, versionID)
	return Promotion{ContentVersionID: versionID, PromotedItem: item}, err
}

// createLibraryItem decrypts the content, or takes the text an admin gave, and calls the Company Records Service with
// the key derived from the content version (§7.6.9 step 7). It is never run in a transaction.
func (a *Authoring) createLibraryItem(ctx context.Context, tenantID uuid.UUID, cv authoring.ContentVersion, r promotionRequest) (portauth.LibraryItem, error) {
	var text string
	if r.Text != nil {
		text = *r.Text
	} else {
		var err error
		if text, err = a.versionText(ctx, tenantID, cv); err != nil {
			return portauth.LibraryItem{}, err
		}
	}
	if utf8.RuneCountInString(text) > MaxPromotionText {
		return portauth.LibraryItem{}, errcode.New(errcode.ValidationFailed, "").WithFields(
			errcode.FieldError{Field: "text", Message: "is longer than a library answer may be"})
	}
	call := portauth.LibraryPromotionCall{
		Title: r.Title, Text: text, OwningDepartmentID: r.OwningDepartmentID, ValidUntil: r.ValidUntil, ReviewBy: r.ReviewBy,
		SourceContentVersionID: cv.ID, SourceTenderID: r.TenderID, RequestedByUserID: r.UserID,
	}
	if call.ValidUntil != nil {
		call.ReviewBy = nil
	}
	return a.d.Promoter.Promote(ctx, tenantID, promotionKey(cv.ID), call)
}

// recordPromotion is the transaction after the call: it locks the Tender and appends LibraryPromotionRecorded. A Tender
// restricted since the check still records the promotion, because the item exists (§7.6.9 step 8). The entry is written
// once for a content version, so a second request that met the first here answers 200.
func (a *Authoring) recordPromotion(ctx context.Context, id identity.Identity, r promotionRequest, versionID uuid.UUID, item portauth.LibraryItem) (idempotency.Result, error) {
	if _, err := a.d.Tenders.Lock(ctx, id.TenantID, r.TenderID); err != nil {
		return idempotency.Result{}, err
	}
	if _, err := a.d.Promotions.PromotedItem(ctx, id.TenantID, r.TenderID, versionID); err == nil {
		return idempotency.Result{Status: 200, Type: ResultLibraryPromotion, ID: versionID}, nil
	} else if !errors.Is(err, authoring.ErrNotFound) {
		return idempotency.Result{}, err
	}
	facts := map[string]any{
		"content_version_id": versionID, "section_id": r.SectionID, "library_item_id": item.ItemID,
		"library_item_version_id": item.VersionID, "library_item_version_no": item.VersionNo, "text_replaced": r.Text != nil,
	}
	if r.Text != nil {
		facts["text_sha256"] = evidence.HashText(*r.Text)
	}
	if _, err := a.append(ctx, id, r.TenderID, authoring.EntryLibraryPromotion, facts); err != nil {
		return idempotency.Result{}, err
	}
	return idempotency.Result{Status: 201, Type: ResultLibraryPromotion, ID: versionID}, nil
}

func (a *Authoring) openPromotion(ctx context.Context, tenantID uuid.UUID, versionID uuid.UUID, ciphertext string) (promotionRequest, error) {
	plain, err := a.d.Crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: pendingTable, RowID: versionID, Ciphertext: ciphertext}})
	if err != nil {
		return promotionRequest{}, err
	}
	var r promotionRequest
	return r, json.Unmarshal(plain[0], &r)
}

// RepairStale repairs the stale rows of this module: a Deliverable step, and a library promotion (§8.6).
func (a *Authoring) RepairStale(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	switch row.ResultType {
	case ResultStepCompletion, ResultStepDeferral:
		return a.repairStep(ctx, row)
	case ResultLibraryPromotion:
		return a.repairPromotion(ctx, row)
	}
	return port.StaleLeft, nil
}

// repairPromotion finishes the second transaction of a promotion whose request stopped after the call: it repeats the
// call with the same key, which answers the item it made, and records the promotion (§7.6.9 step 9).
func (a *Authoring) repairPromotion(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	rec, err := a.d.Writes.Pending(ctx, row.TenantID, row.Key)
	if err != nil || rec == nil || rec.Result != nil || rec.Pending == "" {
		return port.StaleLeft, err
	}
	req, err := a.openPromotion(ctx, row.TenantID, row.ResultID, rec.Pending)
	if err != nil {
		return port.StaleLeft, err
	}
	// The sweep's context names no tenant, so the reads run in a tenant transaction (§8.3 rule 3).
	var cv authoring.ContentVersion
	var restricted bool
	err = a.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		t, err := a.d.Tenders.Lock(ctx, row.TenantID, req.TenderID)
		if err != nil {
			return err
		}
		restricted = t.Restricted
		cv, err = a.d.Reads.ContentVersion(ctx, row.TenantID, req.SectionID, row.ResultID)
		return err
	})
	if err != nil {
		return port.StaleLeft, err
	}
	// Content of a Tender restricted since the request is not sent to the library (§7.6.9 step 5).
	if restricted && req.Text == nil {
		if err := a.d.Writes.Release(ctx, row.TenantID, row.Key); err != nil {
			return port.StaleLeft, err
		}
		return port.StaleReleased, nil
	}
	item, err := a.createLibraryItem(ctx, row.TenantID, cv, req)
	if errors.Is(err, portauth.ErrLibraryRefused) {
		return a.dropPromotion(ctx, row, rec.Fingerprint, req, err)
	}
	if err != nil {
		return port.StaleLeft, err
	}
	actor := identity.Identity{TenantID: row.TenantID, UserID: req.UserID}
	done, err := a.d.Writes.Repair(ctx, row.TenantID, row.Key, rec.Fingerprint, func(ctx context.Context) (*idempotency.Result, error) {
		res, err := a.recordPromotion(ctx, actor, req, row.ResultID, item)
		return &res, err
	})
	if err != nil || !done {
		return port.StaleLeft, err
	}
	return port.StaleRepaired, nil
}

// dropPromotion deletes the row of a promotion Company Records refuses. A 422 is refused for good, so a terminal-failure
// record is written with the deletion (§7.4.14 step 8).
func (a *Authoring) dropPromotion(ctx context.Context, row port.StaleRow, fingerprint string, req promotionRequest, refusal error) (port.StaleOutcome, error) {
	done, err := a.d.Writes.Repair(ctx, row.TenantID, row.Key, fingerprint, func(ctx context.Context) (*idempotency.Result, error) {
		if !errors.Is(refusal, portauth.ErrLibraryUnprocessable) {
			return nil, nil
		}
		if _, err := a.d.Tenders.Lock(ctx, row.TenantID, req.TenderID); err != nil {
			return nil, err
		}
		code := errcode.InternalError
		if e, ok := errcode.As(refusal); ok {
			code = e.Code
		}
		return nil, a.d.Failures.Record(ctx, portlc.TerminalFailure{
			ID: a.newID(), TenantID: row.TenantID, TenderID: &req.TenderID, Operation: ResultLibraryPromotion, SubjectID: &row.ResultID,
			Inputs: map[string]any{"content_version_id": row.ResultID, "section_id": req.SectionID}, Attempts: 1,
			ErrorCode: code.Name(), At: a.now(),
		})
	})
	if err != nil || !done {
		return port.StaleLeft, err
	}
	return port.StaleReleased, nil
}
