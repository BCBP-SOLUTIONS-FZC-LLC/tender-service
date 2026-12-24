//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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

// extractedMeanwhile runs after the first supply is prepared, as an extraction that finishes before the gap's
// transaction does.
type extractedMeanwhile struct {
	portauth.KeySupplier
	after func()
}

func (e *extractedMeanwhile) Supply(ctx context.Context, id identity.Identity, tender uuid.UUID, field, value string) (func(context.Context) error, error) {
	apply, err := e.KeySupplier.Supply(ctx, id, tender, field, value)
	if f := e.after; f != nil {
		e.after = nil
		f()
	}
	return apply, err
}

func TestSuppliedKeyFieldIsReadAgainWhenAnExtractionSupersedesItsVersion(t *testing.T) {
	e := newRegisterEnv(t)
	insertKey(t, e.id.TenantID, e.tender, 1, keyInfo("15 January"))
	g := e.insertGap(t, authoring.GapKeyInformationField, "insurance")
	deps := e.deps
	deps.Keys = &extractedMeanwhile{KeySupplier: e.keys, after: func() { insertKey(t, e.id.TenantID, e.tender, 2, keyInfo("16 January")) }}
	e.svc = svcauth.New(deps)
	value := "Contractor's all risk, 5 million"

	closed, err := e.resolve(e.preparator, "k1", g, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})

	require.NoError(t, err)
	assert.Equal(t, authoring.GapClosed, closed.State)
	view, err := e.keys.Get(e.ctx, e.id, e.tender, svcdoc.KeyQuery{FieldKeys: []string{"insurance"}})
	require.NoError(t, err)
	assert.Equal(t, 2, view.Version.VersionNo)
	assert.Equal(t, value, view.Info.Fields[0].Interpretation["value"], "the value lands on the latest version (§7.3.20 step 6)")
}

// failingApply is a key supplier whose prepared write fails when it runs inside the gap's transaction.
type failingApply struct {
	portauth.KeySupplier
	err error
}

func (f failingApply) Supply(context.Context, identity.Identity, uuid.UUID, string, string) (func(context.Context) error, error) {
	return func(context.Context) error { return f.err }, nil
}

func authoringGapListInsert(t *testing.T, tenant, tender uuid.UUID, subject string, text authoring.GapText) uuid.UUID {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(text)
	require.NoError(t, err)
	sealed, err := openCrypto{}.Encrypt(context.Background(), tenant, "gap", id, b)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, 'required_document', $4, $5)`, id, tenant, tender, subject, sealed)
	require.NoError(t, err)
	return id
}

func authoringGapListIDs(t *testing.T, resp *apiResponse) []string {
	t.Helper()
	var ids []string
	for _, it := range resp.Items(t) {
		ids = append(ids, it["id"].(string))
	}
	return ids
}

func TestGapListRoute_SeveralBadParameters_ReportsEachFieldInOneProblem(t *testing.T) {
	e := newAuthHTTP(t)

	resp := e.api.do(e.id, http.MethodGet, e.path("gaps")+"?limit=0&section_id=x&state=ajar&source=rumour&open_only=maybe", nil)

	resp.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	var problem struct {
		ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(resp.Body, &problem))
	fields := map[string]string{}
	for _, f := range problem.ValidationErrors {
		fields[f.Field] = f.Message
	}
	assert.Len(t, problem.ValidationErrors, 5, "one entry per bad field")
	assert.Equal(t, map[string]string{
		"limit": "is not between 1 and 100", "section_id": "is not a UUID", "state": "is not an allowed value",
		"source": "is not an allowed value", "open_only": "is not a boolean",
	}, fields)
}

func TestGapListRoute_RestrictedTenderWithNoGrant_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	gap := authoringGapListInsert(t, e.id.TenantID, e.tender, "drawings", authoring.GapText{Description: "Missing drawings."})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.preparator.UserID, gomock.Any()).Return(access.Grant{}, nil).Times(1)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	d := e.deps
	d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))

	resp := api.do(e.preparator, http.MethodGet, e.path("gaps"), nil)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), gap.String(), "a refused list names no gap")
}

func TestGapListRoute_CallerOutsideTheTendersDepartments_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	gap := authoringGapListInsert(t, e.id.TenantID, e.tender, "drawings", authoring.GapText{Description: "Missing drawings."})
	stranger := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}
	require.Equal(t, []string{gap.String()}, authoringGapListIDs(t, e.api.do(e.id, http.MethodGet, e.path("gaps"), nil).ok(t, http.StatusOK)),
		"a caller of the Tender's own departments lists the gap")

	resp := e.api.do(stranger, http.MethodGet, e.path("gaps"), nil)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), gap.String(), "a refused list names no gap")
}

func TestGapListRoute_GapsOfOtherTendersAndTenants_NeverAppear(t *testing.T) {
	e := newAuthHTTP(t)
	tenant := e.id.TenantID
	var second uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
		VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, tenant).Scan(&second))
	other := newReadsEnv(t)
	mine := []uuid.UUID{
		authoringGapListInsert(t, tenant, e.tender, "bond", authoring.GapText{Description: "Missing bond."}),
		authoringGapListInsert(t, tenant, e.tender, "drawings", authoring.GapText{Description: "Missing drawings."}),
	}
	foreignTender := authoringGapListInsert(t, tenant, second, "insurance", authoring.GapText{Description: "Missing insurance."})
	foreignTenant := authoringGapListInsert(t, other.id.TenantID, other.tender, "programme", authoring.GapText{Description: "Missing programme."})

	resp := e.api.do(e.id, http.MethodGet, e.path("gaps"), nil).ok(t, http.StatusOK)

	assert.ElementsMatch(t, []string{mine[0].String(), mine[1].String()}, authoringGapListIDs(t, resp))
	assert.NotContains(t, string(resp.Body), foreignTender.String())
	assert.NotContains(t, string(resp.Body), foreignTenant.String())
}

func TestGapListRoute_SeveralGapsOnAPage_EachItemCarriesItsOwnTexts(t *testing.T) {
	e := newAuthHTTP(t)
	text := func(s string) *string { return &s }
	want := map[string]authoring.GapText{}
	for _, g := range []authoring.GapText{
		{Description: "Missing bond.", Assumption: text("The bond follows the client's form.")},
		{Description: "Missing drawings.", Assumption: text("The drawings follow the standard set.")},
		{Description: "Missing insurance."},
		{Description: "Missing programme.", Assumption: text("The programme is the tender programme.")},
	} {
		want[authoringGapListInsert(t, e.id.TenantID, e.tender, uuid.NewString(), g).String()] = g
	}

	resp := e.api.do(e.id, http.MethodGet, e.path("gaps"), nil).ok(t, http.StatusOK)

	require.Len(t, resp.Items(t), len(want))
	for _, it := range resp.Items(t) {
		exp, found := want[it["id"].(string)]
		require.True(t, found, "an item of a gap that was seeded")
		assert.Equal(t, exp.Description, it["description"])
		if exp.Assumption == nil {
			assert.Nil(t, it["assumption"])
		} else {
			assert.Equal(t, *exp.Assumption, it["assumption"])
		}
	}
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

type authoringResolveRow struct {
	State      string
	Resolution string
	Version    int64
	Item       *uuid.UUID
}

func authoringResolveRowOf(t *testing.T, gap uuid.UUID) authoringResolveRow {
	t.Helper()
	var r authoringResolveRow
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, coalesce(resolution::text, ''), record_version,
		clarification_item_id FROM gap WHERE id = $1`, gap).Scan(&r.State, &r.Resolution, &r.Version, &r.Item))
	return r
}

func authoringResolveInsertGap(t *testing.T, tenant, tender uuid.UUID, subject string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(authoring.GapText{Description: "Missing " + subject + "."})
	require.NoError(t, err)
	sealed, err := openCrypto{}.Encrypt(context.Background(), tenant, "gap", id, b)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, 'required_document', $4, $5)`, id, tenant, tender, subject, sealed)
	require.NoError(t, err)
	return id
}

func authoringResolvePath(e *authHTTP, gap uuid.UUID) string {
	return e.path("gaps", gap.String(), "resolution")
}

func authoringResolveBody(action string, extra map[string]any) map[string]any {
	body := map[string]any{"action": action, "record_version": 1}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// authoringResolveAwait moves an open gap to awaiting external input through the route, with no Register item.
func authoringResolveAwait(t *testing.T, e *authHTTP, gap uuid.UUID) map[string]any {
	t.Helper()
	return e.api.keyed(e.preparator, http.MethodPost, authoringResolvePath(e, gap), authoringResolveBody("awaiting_external_input", nil)).
		ok(t, http.StatusOK).JSON(t)
}

// authoringResolveRestrictedAPI is the routes over a restricted Tender whose grant check answers the grant once.
func authoringResolveRestrictedAPI(t *testing.T, e *authHTTP, caller identity.Identity, grant access.Grant) *httpAPI {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), caller.TenantID, e.tender, caller.UserID, gomock.Any()).Return(grant, nil).Times(1)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	d := e.deps
	d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

func TestResolveGapRoute_Refusals_AnswerTheStatusAndCodeAndWriteNothing(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse
	}{
		{name: "a restricted Tender where the caller's grant is below edit", status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				api := authoringResolveRestrictedAPI(t, e, e.preparator, access.Grant{Level: access.LevelView})
				return api.keyed(e.preparator, http.MethodPost, authoringResolvePath(e, gap), authoringResolveBody("not_in_scope", nil))
			}},
		{name: "a restricted Tender the caller holds no grant on", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				api := authoringResolveRestrictedAPI(t, e, e.preparator, access.Grant{})
				return api.keyed(e.preparator, http.MethodPost, authoringResolvePath(e, gap), authoringResolveBody("not_in_scope", nil))
			}},
		{name: "a Tender that does not exist", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				path := "/api/v1/tenders/" + uuid.NewString() + "/gaps/" + gap.String() + "/resolution"
				return e.api.keyed(e.id, http.MethodPost, path, authoringResolveBody("not_in_scope", nil))
			}},
		{name: "a Tender of another tenant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				tenant, tender := uuid.New(), uuid.New()
				require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
				path := "/api/v1/tenders/" + tender.String() + "/gaps/" + gap.String() + "/resolution"
				return e.api.keyed(e.id, http.MethodPost, path, authoringResolveBody("not_in_scope", nil))
			}},
		{name: "a gap of another Tender of the tenant", status: http.StatusNotFound, code: "GAP_NOT_FOUND",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				var tender uuid.UUID
				require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
					VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&tender))
				foreign := authoringResolveInsertGap(t, e.id.TenantID, tender, "bond")
				before := authoringResolveRowOf(t, foreign)
				resp := e.api.keyed(e.preparator, http.MethodPost, authoringResolvePath(e, foreign), authoringResolveBody("not_in_scope", nil))
				assert.Equal(t, before, authoringResolveRowOf(t, foreign), "the other Tender's gap is untouched")
				return resp
			}},
		{name: "a gap of another tenant", status: http.StatusNotFound, code: "GAP_NOT_FOUND",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				other := newReadsEnv(t)
				foreign := authoringResolveInsertGap(t, other.id.TenantID, other.tender, "bond")
				before := authoringResolveRowOf(t, foreign)
				resp := e.api.keyed(e.preparator, http.MethodPost, authoringResolvePath(e, foreign), authoringResolveBody("not_in_scope", nil))
				assert.Equal(t, before, authoringResolveRowOf(t, foreign), "the other tenant's gap is untouched")
				return resp
			}},
		{name: "accepted with an assumption of spaces only", status: http.StatusUnprocessableEntity, code: "GAP_ASSUMPTION_REQUIRED",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				return e.api.keyed(e.reviewer, http.MethodPost, authoringResolvePath(e, gap), authoringResolveBody("accepted", map[string]any{"assumption": "   "}))
			}},
		{name: "accepted with an assumption of tabs and line breaks only", status: http.StatusUnprocessableEntity, code: "GAP_ASSUMPTION_REQUIRED",
			call: func(t *testing.T, e *authHTTP, gap uuid.UUID) *apiResponse {
				return e.api.keyed(e.reviewer, http.MethodPost, authoringResolvePath(e, gap), authoringResolveBody("accepted", map[string]any{"assumption": "\t\n \r\n"}))
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			gap := authoringResolveInsertGap(t, e.id.TenantID, e.tender, "drawings")
			before := authoringResolveRowOf(t, gap)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			resp := tc.call(t, e, gap)

			resp.refused(t, tc.status, tc.code)
			assert.Equal(t, before, authoringResolveRowOf(t, gap), "a refused resolution leaves the gap as it was")
			assert.Equal(t, wrote, writes(), "a refused resolution writes no entry and no event")
		})
	}
}

func TestResolveGapRoute_ReplayAfterTheCallerLostAccessToTheTender_Returns404AndNamesNoGap(t *testing.T) {
	e := newAuthHTTP(t)
	gap := authoringResolveInsertGap(t, e.id.TenantID, e.tender, "drawings")
	body := authoringResolveBody("not_in_scope", nil)
	key := uuid.NewString()
	e.api.do(e.preparator, http.MethodPost, authoringResolvePath(e, gap), body, "Idempotency-Key", key).ok(t, http.StatusOK)
	api := authoringResolveRestrictedAPI(t, e, e.preparator, access.Grant{})

	resp := api.do(e.preparator, http.MethodPost, authoringResolvePath(e, gap), body, "Idempotency-Key", key)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), "drawings", "a refused replay names no gap text")
}

func TestResolveGapRoute_Resolutions_AnswerTheGapAsItIsNow(t *testing.T) {
	assumption := "The drawings follow the client's standard set."
	tenderAdmin := func(e *authHTTP) identity.Identity { return e.id }
	preparator := func(e *authHTTP) identity.Identity { return e.preparator }
	reviewer := func(e *authHTTP) identity.Identity { return e.reviewer }
	cases := []struct {
		name       string
		caller     func(e *authHTTP) identity.Identity
		awaitFirst bool
		action     string
		extra      map[string]any
		state      string
		resolution string
		note       string
	}{
		{name: "supplied on a gap that is not a key information field ignores the value", caller: preparator, action: "supplied",
			extra: map[string]any{"value": "Contractor's all risk"}, state: "closed", resolution: "supplied"},
		{name: "awaiting external input with no Register item", caller: preparator, action: "awaiting_external_input", state: "awaiting_external_input"},
		{name: "accepted on a gap awaiting external input", caller: reviewer, awaitFirst: true, action: "accepted",
			extra: map[string]any{"assumption": assumption}, state: "closed", resolution: "accepted"},
		{name: "supplied on a gap awaiting external input", caller: preparator, awaitFirst: true, action: "supplied", state: "closed", resolution: "supplied"},
		{name: "not in scope on a gap awaiting external input", caller: preparator, awaitFirst: true, action: "not_in_scope", state: "closed", resolution: "not_in_scope"},
		{name: "accepted by a Tender Admin with no department level", caller: tenderAdmin, action: "accepted",
			extra: map[string]any{"assumption": assumption}, state: "closed", resolution: "accepted"},
		{name: "a note of exactly 4000 characters", caller: preparator, action: "not_in_scope", extra: map[string]any{"note": strings.Repeat("n", 4000)},
			state: "closed", resolution: "not_in_scope", note: strings.Repeat("n", 4000)},
		{name: "a note of 4000 characters of two bytes each", caller: preparator, action: "not_in_scope", extra: map[string]any{"note": strings.Repeat("é", 4000)},
			state: "closed", resolution: "not_in_scope", note: strings.Repeat("é", 4000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			gap := authoringResolveInsertGap(t, e.id.TenantID, e.tender, "drawings")
			version := int64(1)
			if tc.awaitFirst {
				version = int64(authoringResolveAwait(t, e, gap)["record_version"].(float64))
			}
			who := tc.caller(e)
			body := map[string]any{"action": tc.action, "record_version": version}
			for k, v := range tc.extra {
				body[k] = v
			}

			got := e.api.keyed(who, http.MethodPost, authoringResolvePath(e, gap), body).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, gap.String(), got["id"])
			assert.Equal(t, tc.state, got["state"])
			row := authoringResolveRowOf(t, gap)
			assert.Equal(t, tc.state, row.State)
			assert.Equal(t, tc.resolution, row.Resolution)
			assert.Equal(t, version+1, row.Version)
			if tc.state != "closed" {
				assert.Nil(t, got["resolution"])
				assert.Nil(t, got["clarification_item_id"], "no Register item is linked")
				assert.Nil(t, row.Item)
				return
			}
			assert.Equal(t, tc.resolution, got["resolution"])
			assert.Equal(t, who.UserID.String(), got["closed_by_subject_id"])
			assert.NotNil(t, got["closed_at"])
			assert.NotContains(t, entryTypes(t, e.tender), "KeyInformationVerified", "a gap of no key field records no key value")
			if tc.note != "" {
				closed := authoring.GapClosed
				page, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 10, State: &closed})
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				require.NotNil(t, page.Items[0].Note)
				assert.Equal(t, tc.note, *page.Items[0].Note, "the note is stored whole in the sealed gap text")
			}
		})
	}
}

// authoringResolveBarrierStore holds each read of a gap until two reads have been made, so that two resolutions both
// read the gap as Open before either writes.
type authoringResolveBarrierStore struct {
	portauth.Store
	mu    sync.Mutex
	reads int
	both  chan struct{}
}

func (s *authoringResolveBarrierStore) Gap(ctx context.Context, tenantID, tenderID, gapID uuid.UUID) (authoring.Gap, error) {
	g, err := s.Store.Gap(ctx, tenantID, tenderID, gapID)
	s.mu.Lock()
	s.reads++
	if s.reads == 2 {
		close(s.both)
	}
	s.mu.Unlock()
	select {
	case <-s.both:
		return g, err
	case <-time.After(30 * time.Second):
		return g, errors.New("the other resolution never read the gap")
	}
}

func TestResolveGap_RacingResolutions_OneWinsAndOneConflicts(t *testing.T) {
	e := newRegisterEnv(t)
	gap := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	barrier := &authoringResolveBarrierStore{both: make(chan struct{})}
	deps := e.deps
	barrier.Store, deps.Store = deps.Store, barrier
	svc := svcauth.New(deps)

	views := make([]svcauth.GapView, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range views {
		wg.Go(func() {
			views[i], errs[i] = svc.ResolveGap(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("race-%d", i), Fingerprint: "race"}, e.tender, gap.ID,
				svcauth.GapResolution{Action: svcauth.ActionNotInScope, RecordVersion: gap.RecordVersion})
		})
	}
	wg.Wait()

	barrier.mu.Lock()
	reads := barrier.reads
	barrier.mu.Unlock()
	require.GreaterOrEqual(t, reads, 2, "both resolutions read the gap before either wrote")
	won, lost := 0, 0
	for i := range errs {
		if errs[i] == nil {
			won++
			assert.Equal(t, authoring.GapClosed, views[i].State)
			continue
		}
		lost++
		assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, errs[i]))
	}
	assert.Equal(t, 1, won, "one resolution wins")
	assert.Equal(t, 1, lost, "the other conflicts")
	row := authoringResolveRowOf(t, gap.ID)
	assert.Equal(t, "closed", row.State)
	assert.Equal(t, gap.RecordVersion+1, row.Version)
	assert.Equal(t, 1, count(entryTypes(t, e.tender), "GapClosed"), "only the winner closed the gap")
	assert.Equal(t, 1, count(outboxTypes(t, e.tender.String()), "TenderGapResolved"), "only the winner enqueued the event")
}

// Who may resolve a gap depends on the action (§7.3.20 steps 6 to 8): supplied and not in scope need a member of a
// working department, which a Tender Admin's role does not give.
func TestResolveGapRoute_CallerWithoutTheStandingForTheAction_Answers403(t *testing.T) {
	e := newAuthHTTP(t)
	gap := authoringResolveInsertGap(t, e.id.TenantID, e.tender, "bond")
	admin := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	// A restricted Tender's edit grant gives a caller with no department the Tender and no role on it.
	granted := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
	api := e.authoringAccessAPI(t, access.Grant{Level: access.LevelEdit})
	cases := []struct {
		name   string
		who    identity.Identity
		action string
	}{
		{"supplied by a Tender Admin in no working department", admin, "supplied"},
		{"not in scope by a Tender Admin in no working department", admin, "not_in_scope"},
		{"supplied with a grant and no department", granted, "supplied"},
		{"not in scope with a grant and no department", granted, "not_in_scope"},
		{"awaiting with a grant and no department", granted, "awaiting_external_input"},
		{"reopen with a grant and no department", granted, "reopen"},
	}
	before := authoringResolveRowOf(t, gap)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api.keyed(tc.who, http.MethodPost, authoringResolvePath(e, gap), authoringResolveBody(tc.action, nil)).
				refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
		})
	}
	assert.Equal(t, before, authoringResolveRowOf(t, gap))
}

func TestResolveGapRoute_AnUnknownRegisterItemFailsEveryAction(t *testing.T) {
	e := newAuthHTTP(t)
	gap := authoringResolveInsertGap(t, e.id.TenantID, e.tender, "bond")
	before := authoringResolveRowOf(t, gap)

	for _, action := range []string{"supplied", "not_in_scope", "awaiting_external_input"} {
		e.api.keyed(e.preparator, http.MethodPost, authoringResolvePath(e, gap),
			authoringResolveBody(action, map[string]any{"clarification_item_id": uuid.New()})).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
	}

	assert.Equal(t, before, authoringResolveRowOf(t, gap))
}

// A note sent with a move to or from Awaiting external input is neither stored nor refused (§7.3.20 step 10). A refusal
// under the lock keeps no key, so the same key runs again with the current version.
func TestResolveGapRoute_AwaitAndReopen_KeepTheStoredTextAndTakeARetryAfterAStaleVersion(t *testing.T) {
	e := newAuthHTTP(t)
	gap := authoringResolveInsertGap(t, e.id.TenantID, e.tender, "bond")
	text := func() (s string) {
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM gap WHERE id = $1`, gap).Scan(&s))
		return s
	}
	stored := text()
	move := func(action string, version int64, key string) *apiResponse {
		return e.api.do(e.preparator, http.MethodPost, authoringResolvePath(e, gap),
			map[string]any{"action": action, "record_version": version, "note": "Waiting for the client."}, "Idempotency-Key", key)
	}

	move("awaiting_external_input", 1, uuid.NewString()).ok(t, http.StatusOK)
	assert.Equal(t, stored, text())

	key := uuid.NewString()
	move("reopen", 1, key).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	got := move("reopen", 2, key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "open", got["state"])
	assert.Equal(t, stored, text())
}

func TestGapListRoute_LimitCursorAndFilters(t *testing.T) {
	e := newAuthHTTP(t)
	for i := range 51 {
		authoringGapListInsert(t, e.id.TenantID, e.tender, fmt.Sprintf("subject-%d", i), authoring.GapText{Description: "Missing."})
	}
	list := func(t *testing.T, query string) *apiResponse {
		t.Helper()
		return e.api.do(e.id, http.MethodGet, e.path("gaps")+query, nil).ok(t, http.StatusOK)
	}
	all := authoringGapListIDs(t, list(t, "?limit=100"))
	require.Len(t, all, 51)
	list(t, "?limit=100").lastPage(t)
	for _, tc := range []struct {
		name, query string
		want        []string
		more        bool
	}{
		{"no limit", "", all[:50], true},
		{"an empty limit", "?limit=", all[:50], true},
		{"a limit of one", "?limit=1", all[:1], true},
		{"an empty cursor", "?limit=1&cursor=", all[:1], true},
		{"the last gap as the cursor", "?cursor=" + web.EncodeID(uuid.MustParse(all[50])), nil, false},
		{"filters that exclude each other", "?state=closed&open_only=true", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := list(t, tc.query)

			assert.Equal(t, tc.want, authoringGapListIDs(t, resp))
			if tc.more {
				assert.NotEmpty(t, resp.Next(t))
			} else {
				resp.lastPage(t)
			}
		})
	}
	// The query is checked before the Tender is read, so it says nothing of whether the Tender exists.
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/gaps?limit=0", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}
