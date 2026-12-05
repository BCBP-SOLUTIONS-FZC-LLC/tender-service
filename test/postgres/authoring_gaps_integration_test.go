//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestGapResolutionsFollowTheRolesAndStates(t *testing.T) {
	e := newRegisterEnv(t)
	scope := e.section(t, "scope")
	_, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	page, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 50, OpenOnly: true})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	fact := page.Items[0]
	assert.Equal(t, "The Section does not state the fact liquidated_damages.", fact.Description,
		"the description is a protected value read back under the gap's own id")

	_, err = e.resolve(e.outsider, "g1", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Error(t, err, "not in scope needs a member of a working department (§7.3.20 step 6)")
	assumption := "The damages clause follows the client's standard form."
	_, err = e.resolve(e.preparator, "g2", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "accepted needs a reviewer or a Tender Admin (§7.3.20 step 7)")
	_, err = e.resolve(e.reviewer, "g3", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted})
	assert.Equal(t, "GAP_ASSUMPTION_REQUIRED", codeName(t, err))
	_, err = e.resolve(e.preparator, "g4", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionReopen})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "only a waiting gap reopens (§7.3.20 step 8)")

	item := e.question(t, "q1", "Which damages rate applies?")
	waiting, err := e.resolve(e.preparator, "g5", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	require.NoError(t, err)
	assert.Equal(t, authoring.GapAwaiting, waiting.State)
	assert.Equal(t, item.ID, *waiting.ClarificationItemID)
	other := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	_, err = e.resolve(e.preparator, "g6", other, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "a Register item serves at most one gap (§7.3.20 step 8)")

	reopened, err := e.resolve(e.preparator, "g7", waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionReopen})
	require.NoError(t, err)
	assert.Equal(t, authoring.GapOpen, reopened.State)
	assert.Nil(t, reopened.ClarificationItemID, "the reopen clears the item link")

	_, err = e.resolve(e.reviewer, "g8", reopened.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption,
		RecordVersion: reopened.RecordVersion - 1})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	accepted, err := e.resolve(e.reviewer, "g9", reopened.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
	require.NoError(t, err)
	assert.Equal(t, authoring.GapClosed, accepted.State)
	assert.Equal(t, authoring.ResolutionAccepted, *accepted.Resolution)
	assert.Equal(t, e.reviewer.UserID, *accepted.ClosedBy)
	assert.Equal(t, assumption, *accepted.Assumption, "the assumption stays in the gap's protected value (§7.3.20 step 10)")
	again, err := e.resolve(e.reviewer, "g9", reopened.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
	require.NoError(t, err, "the same key replays the resolution")
	assert.Equal(t, accepted.RecordVersion, again.RecordVersion)
	_, err = e.resolve(e.preparator, "g10", accepted.Gap, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "a closed gap refuses every action (§7.3.20 step 9)")

	var hash string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'assumption_hash' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'GapClosed'`, e.tender).Scan(&hash))
	assert.Len(t, hash, 64, "GapClosed carries the SHA-256 of the assumption")
	types := entryTypes(t, e.tender)
	assert.Equal(t, 2, count(types, "GapMoved"), "the wait and the reopen each append GapMoved")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderGapAccepted")

	closed := authoring.GapClosed
	list, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 1, State: &closed})
	require.NoError(t, err)
	assert.Len(t, list.Items, 1)
	assert.Nil(t, list.Next)
}

func TestSuppliedKeyFieldIsRecordedWithTheGapClose(t *testing.T) {
	e := newRegisterEnv(t)
	insertKey(t, e.id.TenantID, e.tender, 1, keyInfo("15 January"))
	g := e.insertGap(t, authoring.GapKeyInformationField, "insurance")

	_, err := e.resolve(e.preparator, "k1", g, svcauth.GapResolution{Action: svcauth.ActionSupplied})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "a supplied key field names its value")
	value := "Contractor's all risk, 5 million"
	_, err = e.resolve(e.preparator, "k2", g, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value, RecordVersion: g.RecordVersion + 1})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	view, err := e.keys.Get(e.ctx, e.id, e.tender, svcdoc.KeyQuery{FieldKeys: []string{"insurance"}})
	require.NoError(t, err)
	assert.Equal(t, documents.OutcomeNoSupport, view.Info.Fields[0].Outcome, "a refused gap close leaves the field as it was: one transaction (§7.3.20 step 6)")

	closed, err := e.resolve(e.preparator, "k3", g, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})
	require.NoError(t, err)
	assert.Equal(t, authoring.ResolutionSupplied, *closed.Resolution)
	view, err = e.keys.Get(e.ctx, e.id, e.tender, svcdoc.KeyQuery{FieldKeys: []string{"insurance"}})
	require.NoError(t, err)
	f := view.Info.Fields[0]
	assert.Equal(t, documents.OutcomeFound, f.Outcome)
	assert.Equal(t, documents.ProvenancePerson, f.Provenance, "provenanced to the caller")
	assert.Equal(t, e.preparator.UserID, *f.SuppliedBy)
	assert.Equal(t, value, f.Interpretation["value"])
	assert.Equal(t, []string{"KeyInformationVerified", "GapClosed"}, entryTypes(t, e.tender)[len(entryTypes(t, e.tender))-2:])
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderGapResolved")
}

// failingApply is a key supplier whose prepared write fails when it runs inside the gap's transaction.
type failingApply struct {
	portauth.KeySupplier
	err error
}

func (f failingApply) Supply(context.Context, identity.Identity, uuid.UUID, string, string) (func(context.Context) error, error) {
	return func(context.Context) error { return f.err }, nil
}

func TestGapWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newRegisterEnv(t)
	tenant := e.id.TenantID
	// The gap is read back after the commit, so a failed read-back is swept on the reads and the replays (fr).
	f, fr := newArmedFaults(t), newArmedFaults(t)
	f.spare("Crypto.Decrypt", "Store.Gap")
	svc, svcR := e.failing(f), e.failing(fr)
	insertKey(t, tenant, e.tender, 1, keyInfo("15 January"))
	item := e.question(t, "gap-question", "Which drawings apply?")

	none := authoring.GapAwaiting
	empty, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 10, State: &none})
	require.NoError(t, err)
	assert.Empty(t, empty.Items, "no gap waits yet")

	waits := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	supplies := e.insertGap(t, authoring.GapKeyInformationField, "insurance")
	accepts := e.insertGap(t, authoring.GapRequiredDocument, "bond")
	leaves := e.insertGap(t, authoring.GapRequiredDocument, "programme")
	resolve := func(who identity.Identity, svc *svcauth.Authoring, key string, g authoring.Gap, in svcauth.GapResolution) (svcauth.GapView, error) {
		if in.RecordVersion == 0 {
			in.RecordVersion = g.RecordVersion
		}
		return svc.ResolveGap(e.ctx, who, &write.Key{Value: key, Fingerprint: "fp-" + in.Action}, e.tender, g.ID, in)
	}

	page := sweepInSubtest(t, "list", fr, tenant, func(int) error {
		got, err := svcR.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 1})
		if err == nil {
			require.Len(t, got.Items, 1)
			require.NotNil(t, got.Next, "more gaps follow the first")
		}
		return err
	})
	assert.Contains(t, page, "Store.Gaps")
	assert.Contains(t, page, "Crypto.Decrypt")

	sweepRefusal(t, "unknown-gap", fr, tenant, "GAP_NOT_FOUND", func(attempt int) error {
		_, err := svcR.ResolveGap(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("unknown-%d", attempt), Fingerprint: "fp"}, e.tender, uuid.New(),
			svcauth.GapResolution{Action: svcauth.ActionNotInScope, RecordVersion: 1})
		return err
	})
	missing := uuid.New()
	failed := sweepRefusal(t, "unknown-item", fr, tenant, "CLARIFICATION_NOT_FOUND", func(attempt int) error {
		_, err := resolve(e.preparator, svcR, fmt.Sprintf("unknown-item-%d", attempt), waits, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &missing})
		return err
	})
	assert.Contains(t, failed, "Store.Clarification")
	failed = sweepRefusal(t, "stale-await", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := resolve(e.preparator, svcR, fmt.Sprintf("stale-await-%d", attempt), waits,
			svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID, RecordVersion: waits.RecordVersion + 7})
		return err
	})
	assert.Contains(t, failed, "Store.AwaitGap")

	note := "Asked of the client."
	var waiting svcauth.GapView
	failed = sweepInSubtest(t, "await", f, tenant, func(attempt int) error {
		var err error
		waiting, err = resolve(e.preparator, svc, fmt.Sprintf("await-%d", attempt), waits,
			svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID, Note: &note})
		return err
	})
	assert.Contains(t, failed, "Crypto.Encrypt", "a note reseals the gap's text")
	assert.Contains(t, failed, "Store.AwaitGap")
	assert.Contains(t, failed, "Evidence.Append")
	assert.Equal(t, authoring.GapAwaiting, waiting.State)
	awaitKey := fmt.Sprintf("await-%d", len(failed)+1)
	var again svcauth.GapView
	sweepInSubtest(t, "replay-await", fr, tenant, func(int) error {
		var err error
		again, err = resolve(e.preparator, svcR, awaitKey, waits, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID, Note: &note})
		return err
	})
	assert.Equal(t, waiting.RecordVersion, again.RecordVersion, "a repeat of the key answers with the gap as it is")
	_, err = resolve(e.preparator, svc, "await-twice", waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "only an open gap waits")

	var reopened svcauth.GapView
	failed = sweepInSubtest(t, "reopen", f, tenant, func(attempt int) error {
		var err error
		reopened, err = resolve(e.preparator, svc, fmt.Sprintf("reopen-%d", attempt), waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionReopen})
		return err
	})
	assert.Contains(t, failed, "Store.ReopenGap")
	assert.Equal(t, authoring.GapOpen, reopened.State)

	assumption := "The bond follows the standard form."
	failed = sweepRefusal(t, "stale-accept", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := resolve(e.reviewer, svcR, fmt.Sprintf("stale-accept-%d", attempt), accepts,
			svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption, RecordVersion: accepts.RecordVersion + 7})
		return err
	})
	assert.Contains(t, failed, "Store.CloseGap")
	var accepted svcauth.GapView
	failed = sweepInSubtest(t, "accept", f, tenant, func(attempt int) error {
		var err error
		accepted, err = resolve(e.reviewer, svc, fmt.Sprintf("accept-%d", attempt), accepts,
			svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
		return err
	})
	assert.Contains(t, failed, "Store.CloseGap")
	assert.Contains(t, failed, "Outbox.Enqueue")
	assert.Equal(t, authoring.GapClosed, accepted.State)

	value := "Contractor's all risk, 5 million"
	failed = sweepInSubtest(t, "supply", f, tenant, func(attempt int) error {
		_, err := resolve(e.preparator, svc, fmt.Sprintf("supply-%d", attempt), supplies, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})
		return err
	})
	assert.Contains(t, failed, "Keys.Supply")
	failed = sweepInSubtest(t, "leave", f, tenant, func(attempt int) error {
		_, err := resolve(e.preparator, svc, fmt.Sprintf("leave-%d", attempt), leaves, svcauth.GapResolution{Action: svcauth.ActionNotInScope, Note: &note})
		return err
	})
	assert.Contains(t, failed, "Tenders.WorkingDepartments")
	assert.Contains(t, failed, "Store.CloseGap")
	_, err = resolve(e.preparator, svc, awaitKey, waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err), "a key used with another body is refused before anything else")

	// A key field whose write fails inside the gap's transaction leaves the gap open.
	broken := e.insertGap(t, authoring.GapKeyInformationField, "retention")
	deps := e.deps
	refused := errors.New("the key write was refused")
	deps.Keys = failingApply{err: refused}
	before := tenantRows(t, tenant)
	_, err = resolve(e.preparator, svcauth.New(deps), "broken-supply", broken, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})
	assert.ErrorIs(t, err, refused)
	assert.Equal(t, before, tenantRows(t, tenant), "the refused key write rolls the whole resolution back")

	// A gap whose sealed text is not a text object cannot be listed.
	garbled := e.insertGap(t, authoring.GapRequiredDocument, "garbled")
	sealed, err := openCrypto{}.Encrypt(context.Background(), tenant, "gap", garbled.ID, []byte("not json"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE gap SET protected = $2 WHERE id = $1`, garbled.ID, sealed)
	require.NoError(t, err)
	_, err = e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 50})
	var syntax *json.SyntaxError
	assert.ErrorAs(t, err, &syntax)

	closeTender(t, e.tender)
	_, err = resolve(e.preparator, svc, "closed", broken, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no gap resolution")

	closedState := authoring.GapClosed
	closed, err := e.store.Gap(e.ctx, tenant, e.tender, leaves.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.ResolutionNotInScope, *closed.Resolution)
	view, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 50, State: &closedState})
	require.NoError(t, err)
	for _, g := range view.Items {
		if g.ID == leaves.ID {
			assert.Equal(t, note, *g.Note, "a closing note stays in the gap's sealed text")
		}
	}
}
