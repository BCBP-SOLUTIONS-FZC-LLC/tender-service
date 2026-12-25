package documents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	DecisionAttach    = "attach"
	DecisionNewTender = "new_tender"
	DecisionReject    = "reject"

	resultHandover   = "handover"
	reasonRejected   = "handover_rejected"
	reasonExpired    = "handover_expired"
	expiryJob        = "deadline"
	expiryBatch      = 100
	maxNoteRunes     = 2000
	handoverRejected = "rejected"
	handoverExpired  = "expired"
)

// HandoverDecision is what a person decides on a held mail.
type HandoverDecision struct {
	Decision string
	TenderID *uuid.UUID
	Title    *string
	ClientID *uuid.UUID
	Note     *string
}

type DecisionResult struct {
	Handover HandoverView
	Filed    int
	Deleted  int
}

type ReopenResult struct {
	Handover HandoverView
	Restored int
}

var _ portlc.HandoverExpiry = (*Handovers)(nil)

// WithExpiry names the claim and the transactions of the expiry pass (LLD §7.1.19).
func (h *Handovers) WithExpiry(claims portlc.HandoverClaimer, tx port.Transactor) *Handovers {
	h.claims, h.tx = claims, tx
	return h
}

// Decide attaches a held handover to a live Tender, records it as a new Tender, or rejects it (LLD §7.1.17).
func (h *Handovers) Decide(ctx context.Context, id identity.Identity, key *write.Key, handoverID uuid.UUID, d HandoverDecision) (DecisionResult, bool, error) {
	if err := h.docs.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return DecisionResult{}, false, err
	}
	if err := d.validate(); err != nil {
		return DecisionResult{}, false, err
	}
	if _, done, err := h.docs.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return DecisionResult{}, false, err
		}
		out, err := h.decided(ctx, id, handoverID)
		return out, true, err
	}
	stored, err := h.read(ctx, id.TenantID, handoverID)
	if err != nil {
		return DecisionResult{}, false, err
	}
	if stored.State != lifecycle.HandoverHeld {
		return DecisionResult{}, false, errcode.New(errcode.HandoverNotHeld, "")
	}
	plan, err := h.plan(ctx, id, stored, d)
	if err != nil {
		return DecisionResult{}, false, err
	}
	var filed []documents.Version
	var tenderID *uuid.UUID
	replayed, err := h.docs.local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		filed, tenderID, err = h.apply(ctx, id, handoverID, d, plan)
		return idempotency.Result{Status: 200, Type: resultHandover, ID: handoverID}, err
	})
	if err != nil {
		return DecisionResult{}, false, err
	}
	if tenderID != nil && !replayed {
		h.docs.settle(ctx, id.TenantID, *tenderID, filed, nil)
		h.count(handoverMatched)
	} else if !replayed {
		h.count(handoverRejected)
	}
	out, err := h.decided(ctx, id, handoverID)
	return out, replayed, err
}

func (d HandoverDecision) validate() error {
	var bad []errcode.FieldError
	add := func(ok bool, field, msg string) {
		if !ok {
			bad = append(bad, errcode.FieldError{Field: field, Message: msg})
		}
	}
	within := func(s *string, hi int) bool {
		if s == nil {
			return true
		}
		n := utf8.RuneCountInString(*s)
		return n >= 1 && n <= hi
	}
	add(d.Decision == DecisionAttach || d.Decision == DecisionNewTender || d.Decision == DecisionReject, "decision", "is attach, new_tender or reject")
	add(within(d.Title, maxTitleRunes), "title", "is 1 to 300 characters")
	add(within(d.Note, maxNoteRunes), "note", "is 1 to 2000 characters")
	if len(bad) > 0 {
		return errcode.New(errcode.ValidationFailed, "").WithFields(bad...)
	}
	return nil
}

// decisionPlan is what a decision reads and seals before its transaction.
type decisionPlan struct {
	tender      lifecycle.Tender
	holders     []uuid.UUID
	required    profile.RequiredDocumentsInput
	input       lifecycle.NewTender
	departments []uuid.UUID
	retention   int
	entryID     uuid.UUID
	note        *evidence.Text
}

func (h *Handovers) plan(ctx context.Context, id identity.Identity, stored lifecycle.Handover, d HandoverDecision) (decisionPlan, error) {
	plan := decisionPlan{entryID: h.docs.newID()}
	var err error
	switch d.Decision {
	case DecisionAttach:
		err = h.planAttach(ctx, id, d, &plan)
	case DecisionNewTender:
		err = h.planNewTender(ctx, id, stored, d, &plan)
	default:
		plan.retention, err = h.versions.RetentionDays(ctx, id.TenantID)
	}
	if err != nil || d.Note == nil {
		return plan, err
	}
	plan.note, err = write.EntryText(ctx, h.crypto, id, plan.entryID, map[string]string{"note": *d.Note})
	return plan, err
}

// planAttach requires a live Tender the caller may edit (LLD §7.1.17 step 3).
func (h *Handovers) planAttach(ctx context.Context, id identity.Identity, d HandoverDecision, plan *decisionPlan) error {
	if d.TenderID == nil {
		return errcode.New(errcode.HandoverTargetInvalid, "")
	}
	t, err := h.docs.tenders.Load(ctx, id, *d.TenderID, access.LevelEdit, true)
	if withoutStanding(err) {
		return errcode.New(errcode.HandoverTargetInvalid, "")
	}
	if err != nil {
		return err
	}
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	plan.tender, plan.holders = t, h.docs.tenders.Holders(ctx, t, id.UserID)
	plan.required, err = prepareRequired(ctx, h.docs.hooks, id.TenantID, t.Regime)
	return err
}

// planNewTender takes the title and client of the request, or the mail's subject and the client of its sender (LLD
// §7.1.17 step 6).
func (h *Handovers) planNewTender(ctx context.Context, id identity.Identity, stored lifecycle.Handover, d HandoverDecision,
	plan *decisionPlan,
) error {
	contents, err := h.contents(ctx, id.TenantID, []lifecycle.Handover{stored})
	if err != nil {
		return err
	}
	var content lifecycle.HandoverContent
	if contents[0] != nil {
		content = *contents[0]
	}
	title := content.Subject
	if d.Title != nil {
		title = *d.Title
	}
	plan.input = lifecycle.NewTender{Title: enquiryTitle(title), ClientID: d.ClientID}
	var client portlc.Client
	switch {
	case d.ClientID != nil:
		if client, err = h.intake.CheckClient(ctx, id.TenantID, d.ClientID); err != nil {
			return err
		}
	case content.Sender != nil:
		// A sender that no single client has leaves the Tender with no client.
		ids, err := h.matcher.MatchClients(ctx, id.TenantID, *content.Sender)
		if err == nil && len(ids) == 1 {
			if c, err := h.intake.CheckClient(ctx, id.TenantID, &ids[0]); err == nil {
				client, plan.input.ClientID = c, &ids[0]
			}
		}
	}
	plan.input.TakeClientDetails(client.Sector, client.Region)
	plan.departments = h.intake.TenderBDDepartments(ctx, id.TenantID)
	return nil
}

func enquiryTitle(subject string) string {
	title := []rune(strings.TrimSpace(subject))
	if len(title) == 0 {
		return untitledEnquiry
	}
	return string(title[:min(len(title), maxTitleRunes)])
}

// apply is the decision's transaction. It answers the versions it filed and the Tender the handover now names.
func (h *Handovers) apply(ctx context.Context, id identity.Identity, handoverID uuid.UUID, d HandoverDecision, plan decisionPlan,
) ([]documents.Version, *uuid.UUID, error) {
	locked, err := h.store.LockHandover(ctx, id.TenantID, handoverID)
	if err != nil {
		return nil, nil, err
	}
	if locked.State != lifecycle.HandoverHeld {
		return nil, nil, errcode.New(errcode.HandoverNotHeld, "")
	}
	var filed []documents.Version
	var tenderID *uuid.UUID
	chain := id.TenantID
	if locked.MatchedTenderID != nil {
		chain = *locked.MatchedTenderID
	}
	var reason any
	switch d.Decision {
	case DecisionAttach:
		t, err := h.docs.tenders.Lock(ctx, id.TenantID, plan.tender.ID)
		if err != nil {
			return nil, nil, err
		}
		if t.State.Closed() {
			return nil, nil, errcode.New(errcode.TenderClosed, "")
		}
		if _, err := h.store.Attach(ctx, id.TenantID, handoverID, portlc.NewTenderLink{TenderID: t.ID, By: id.UserID}); err != nil {
			return nil, nil, err
		}
		if filed, err = h.fileVersions(ctx, id, handoverID, t, plan.holders); err != nil {
			return nil, nil, err
		}
		tenderID, chain = &t.ID, t.ID
	case DecisionNewTender:
		t, _, err := h.intake.RecordReceived(ctx, portlc.ReceivedTender{
			TenantID: id.TenantID, Input: plan.input, ReceivedAt: locked.ReceivedAt, TraceID: id.RequestID,
			Departments: plan.departments, By: &id.UserID,
		})
		if err != nil {
			return nil, nil, err
		}
		if _, err := h.store.RecordNewTender(ctx, id.TenantID, handoverID, portlc.NewTenderLink{TenderID: t.ID, By: id.UserID}); err != nil {
			return nil, nil, err
		}
		if filed, err = h.fileVersions(ctx, id, handoverID, t, nil); err != nil {
			return nil, nil, err
		}
		tenderID, chain = &t.ID, t.ID
	default:
		if _, err := h.store.Reject(ctx, id.TenantID, handoverID, id.UserID); err != nil {
			return nil, nil, err
		}
		if err := h.rejectVersions(ctx, id, handoverID, chain, plan.retention); err != nil {
			return nil, nil, err
		}
		reason = "declined"
	}
	payload := map[string]any{
		"handover_id": handoverID, "tender_id": optUUID(tenderID), "outcome": d.Decision, "reason": reason,
		"actor_kind": string(evidence.ActorPerson),
	}
	if plan.note != nil {
		payload["text_sha256"] = plan.note.SHA256
	}
	if _, err := h.docs.evidence.Append(ctx, evidence.Draft{
		ID: plan.entryID, TenantID: id.TenantID, ChainKey: chain, OccurredAt: h.docs.now(), EntryType: lifecycle.EntryHandoverDecided,
		Actor: person(id), Payload: payload, TraceID: id.RequestID, Text: plan.note,
	}); err != nil {
		return nil, nil, err
	}
	if d.Decision == DecisionAttach && h.docs.hooks != nil {
		return filed, tenderID, h.docs.hooks.CheckRequiredDocuments(ctx, id, *tenderID, plan.required)
	}
	return filed, tenderID, nil
}

// fileVersions files the held versions one by one in the order of their ids (LLD §7.1.17 steps 4 and 5).
func (h *Handovers) fileVersions(ctx context.Context, id identity.Identity, handoverID uuid.UUID, t lifecycle.Tender,
	holders []uuid.UUID,
) ([]documents.Version, error) {
	held, err := h.versions.HandoverVersions(ctx, id.TenantID, handoverID)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(held, func(a, b documents.Version) int { return slices.Compare(a.ID[:], b.ID[:]) })
	var filed []documents.Version
	for _, v := range held {
		if v.TenderID != nil || v.DeletedAt != nil {
			continue
		}
		out, err := h.versions.FileVersion(ctx, id.TenantID, v.ID, t.ID)
		if err != nil {
			return nil, err
		}
		filed = append(filed, out)
		entry, facts := documents.EntryReceived, receivedFacts(out)
		if out.DuplicateOfID != nil {
			entry, facts["duplicate_of_id"] = documents.EntryDuplicate, *out.DuplicateOfID
		}
		if _, err := h.append(ctx, id.TenantID, t.ID, entry, person(id), id.RequestID, facts); err != nil {
			return nil, err
		}
		if out.ScanState.Blocked() {
			continue
		}
		var events []port.Event
		if out.AnnouncedAt != nil {
			events = append(events, h.docs.receivedEvent(t, out))
		}
		if t.State != lifecycle.StateReceived {
			ev, err := h.docs.addendumEvent(ctx, t, out, false, holders)
			if err != nil {
				return nil, err
			}
			events = append(events, ev)
		}
		if len(events) > 0 {
			if err := h.docs.outbox.Enqueue(ctx, events...); err != nil {
				return nil, err
			}
		}
	}
	return filed, nil
}

// rejectVersions soft-deletes the files of a rejected handover (LLD §7.1.17 step 7). A held version has no Tender, so
// its deletion publishes nothing.
func (h *Handovers) rejectVersions(ctx context.Context, id identity.Identity, handoverID, chain uuid.UUID, retention int) error {
	deleted, err := h.versions.SoftDeleteHandover(ctx, id.TenantID, handoverID, reasonRejected, h.docs.now().AddDate(0, 0, retention))
	if err != nil || len(deleted) == 0 {
		return err
	}
	versions, err := h.versions.HandoverVersions(ctx, id.TenantID, handoverID)
	if err != nil {
		return err
	}
	for _, v := range versions {
		if slices.Contains(deleted, v.ID) {
			if _, err := h.append(ctx, id.TenantID, chain, documents.EntryDeleted, person(id), id.RequestID, documents.DeletedFacts(v)); err != nil {
				return err
			}
		}
	}
	return nil
}

// decided reads what a decision, or its replay, answers.
func (h *Handovers) decided(ctx context.Context, id identity.Identity, handoverID uuid.UUID) (DecisionResult, error) {
	view, files, err := h.view(ctx, id, handoverID)
	if err != nil {
		return DecisionResult{}, err
	}
	out := DecisionResult{Handover: view}
	for _, v := range files {
		switch {
		case v.DeletedReason != nil && *v.DeletedReason == reasonRejected:
			out.Deleted++
		// The decision filed what was held: a filed version keeps the handover's object key, and one recorded afterwards
		// takes the Tender's (LLD §3.4, §7.1.17 step 4).
		case view.State.Filed() && v.ObjectKey == documents.HandoverObjectKey(id.TenantID, handoverID, v.ID):
			out.Filed++
		}
	}
	return out, nil
}

func (h *Handovers) view(ctx context.Context, id identity.Identity, handoverID uuid.UUID) (HandoverView, []documents.Version, error) {
	stored, err := h.read(ctx, id.TenantID, handoverID)
	if err != nil {
		return HandoverView{}, nil, err
	}
	views, files, err := h.views(ctx, id, []lifecycle.Handover{stored})
	if err != nil {
		return HandoverView{}, nil, err
	}
	return views[0], files[0], nil
}

// Reopen holds an expired handover again and restores its files (LLD §7.1.18).
func (h *Handovers) Reopen(ctx context.Context, id identity.Identity, key *write.Key, handoverID uuid.UUID) (ReopenResult, bool, error) {
	if err := h.docs.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return ReopenResult{}, false, err
	}
	if first, done, err := h.docs.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return ReopenResult{}, false, err
		}
		view, _, err := h.view(ctx, id, handoverID)
		return ReopenResult{Handover: view, Restored: first.Count}, true, err
	}
	if _, err := h.read(ctx, id.TenantID, handoverID); err != nil {
		return ReopenResult{}, false, err
	}
	holdDays, err := h.store.HoldDays(ctx, id.TenantID)
	if err != nil {
		return ReopenResult{}, false, err
	}
	var restored int
	replayed, err := h.docs.local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		restored, err = h.reopen(ctx, id, handoverID, holdDays)
		return idempotency.Result{Status: 200, Type: resultHandover, ID: handoverID, Count: restored}, err
	})
	if err != nil {
		return ReopenResult{}, false, err
	}
	// A concurrent duplicate found the first request's row at its claim, so this run restored nothing itself.
	if replayed {
		first, _, err := h.docs.writes.Replay(ctx, id.TenantID, key)
		if err != nil {
			return ReopenResult{}, false, err
		}
		restored = first.Count
	}
	view, _, err := h.view(ctx, id, handoverID)
	return ReopenResult{Handover: view, Restored: restored}, replayed, err
}

func (h *Handovers) reopen(ctx context.Context, id identity.Identity, handoverID uuid.UUID, holdDays int) (int, error) {
	refused := errcode.New(errcode.HandoverReopenRefused, "")
	locked, err := h.store.LockHandover(ctx, id.TenantID, handoverID)
	if err != nil {
		return 0, err
	}
	if locked.State != lifecycle.HandoverRejected || locked.RejectionReason == nil || *locked.RejectionReason != lifecycle.RejectedExpired {
		return 0, refused
	}
	versions, err := h.versions.HandoverVersions(ctx, id.TenantID, handoverID)
	if err != nil {
		return 0, err
	}
	restored, err := h.store.Reopen(ctx, id.TenantID, handoverID, holdDays)
	if errors.Is(err, lifecycle.ErrReopenRefused) {
		return 0, refused
	}
	if err != nil {
		return 0, err
	}
	chain := id.TenantID
	if locked.MatchedTenderID != nil {
		chain = *locked.MatchedTenderID
	}
	facts := map[string]any{"handover_id": handoverID, "tender_id": optUUID(locked.MatchedTenderID)}
	if _, err := h.append(ctx, id.TenantID, chain, lifecycle.EntryHandoverReopened, person(id), id.RequestID, facts); err != nil {
		return 0, err
	}
	for _, v := range versions {
		if v.DeletedReason == nil || *v.DeletedReason != reasonExpired {
			continue
		}
		v.DeletedAt, v.DeletedReason, v.PurgeDueAt = nil, nil, nil
		if _, err := h.append(ctx, id.TenantID, chain, documents.EntryRestored, person(id), id.RequestID, documents.RestoredFacts(v)); err != nil {
			return 0, err
		}
	}
	return restored, nil
}

// ExpireDue rejects the held handovers past their hold time, one transaction each (LLD §7.1.19).
func (h *Handovers) ExpireDue(ctx context.Context) (int, error) {
	total := 0
	for {
		due, err := h.claims.ClaimExpired(ctx, expiryBatch)
		if err != nil {
			return total, err
		}
		done := 0
		for _, c := range due {
			expired, err := h.expire(ctx, c)
			if err != nil {
				return total, err
			}
			if expired {
				done++
				h.count(handoverExpired)
			}
		}
		total += done
		if len(due) < expiryBatch || done == 0 {
			return total, nil
		}
	}
}

func (h *Handovers) expire(ctx context.Context, c lifecycle.Handover) (bool, error) {
	var expired bool
	err := h.tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
		closed, err := h.store.Expire(ctx, c.TenantID, c.ID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		days, err := h.versions.RetentionDays(ctx, c.TenantID)
		if err != nil {
			return err
		}
		if _, err := h.versions.SoftDeleteHandover(ctx, c.TenantID, c.ID, reasonExpired, h.docs.now().AddDate(0, 0, days)); err != nil {
			return err
		}
		chain := c.TenantID
		if closed.MatchedTenderID != nil {
			chain = *closed.MatchedTenderID
		}
		_, err = h.append(ctx, c.TenantID, chain, lifecycle.EntryHandoverDecided, evidence.JobActor(expiryJob), "", map[string]any{
			"handover_id": c.ID, "tender_id": nil, "outcome": DecisionReject, "reason": lifecycle.RejectedExpired,
			"actor_kind": string(evidence.ActorSystem),
		})
		expired = err == nil
		return err
	})
	return expired, err
}
