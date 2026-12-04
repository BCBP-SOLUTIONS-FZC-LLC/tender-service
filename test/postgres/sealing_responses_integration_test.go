//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// respEngine answers the node read of an instance and records the outside answers posted to it.
type respEngine struct {
	live  map[uuid.UUID][]string
	calls []respCall
	err   error
}

type respCall struct {
	caller   uuid.UUID
	instance uuid.UUID
	node     string
	vars     map[string]any
	key      string
}

func (e *respEngine) Instance(_ context.Context, _, id uuid.UUID) (portlc.Instance, error) {
	return portlc.Instance{ID: id, LiveNodes: e.live[id]}, nil
}

func (e *respEngine) CompleteNode(_ context.Context, caller identity.Identity, instance uuid.UUID, node string, vars map[string]any, key string) error {
	e.calls = append(e.calls, respCall{caller: caller.UserID, instance: instance, node: node, vars: vars, key: key})
	if e.err == nil {
		e.live[instance] = nil
	}
	return e.err
}

type respEnv struct {
	svc    *svcseal.Responses
	lock   *lockHook
	engine *respEngine
	id     identity.Identity
	tender uuid.UUID
	ctx    context.Context
}

const respProfile = `{"intake_flow":{"response_nodes":{"award":"AwaitAward","qualification_result":"AwaitQualification"}}}`

func newRespEnv(t *testing.T, state ...string) *respEnv {
	t.Helper()
	return newRespEnvWith(t, nil, state...)
}

// newRespEnvWith builds the service with every port of its dependencies wrapped by f, when f is set.
func newRespEnvWith(t *testing.T, f *faults, state ...string) *respEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	for _, s := range state {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
		require.NoError(t, err)
	}
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	// An explicit grant admits the caller to a restricted Tender, which a Tender Admin's role does not.
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store),
		wrapped[portlc.Store](t, f, "TenderStore", lifecyclemocks.NewMockStore, portlc.Store(store)),
		wrapped[port.EvidenceLog](t, f, "TenderEvidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "TenderOutbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, openCrypto{})
	prof, err := profile.Parse([]byte(respProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	e := &respEnv{engine: &respEngine{live: map[uuid.UUID][]string{}}, lock: &lockHook{TenderAccess: svclc.NewGate(tenders)}, tender: tender, ctx: asTenant(tenant),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	deps := svcseal.ResponseDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Refs: pgseal.NewStore(pool), Tenders: e.lock, Moves: tenders, Reader: e.engine,
		Engine: e.engine, Profiles: profiles, Failures: svclc.NewRecorder(store, pgevidence.NewLog(), "counterparty_response"),
		Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes,
	}
	if f != nil {
		faultDeps(t, f, &deps)
		deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	}
	e.svc = svcseal.NewResponses(deps)
	return e
}

func (e *respEnv) record(key string, in svcseal.ResponseInput) (svcseal.Response, bool, error) {
	if in.ReceivedAt.IsZero() {
		in.ReceivedAt = time.Now().UTC().Truncate(time.Second)
	}
	return e.svc.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, in)
}

func (e *respEnv) correct(key string, of uuid.UUID, in svcseal.CorrectInput) (svcseal.Response, bool, error) {
	if in.ReceivedAt.IsZero() {
		in.ReceivedAt = time.Now().UTC().Truncate(time.Second)
	}
	return e.svc.Correct(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, of, in)
}

func respStageState(t *testing.T, stage uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&s))
	return s
}

func respAward(favourable bool) svcseal.ResponseInput {
	in := svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: &favourable, AwardedOn: new("2026-12-03")}
	if favourable {
		in.AwardKind, in.ContractValue, in.Currency = new("letter_of_award"), new("2500000.50"), new("AED")
	}
	return in
}

func TestRecordFavourableAwardWinsAndAnswersTheWorkflow(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	reason := "Best technical score."

	in := respAward(true)
	in.ReasonCategory, in.Competitors = new("best_value"), []sealing.Competitor{{Name: "Rival LLC", Price: new("2900000.00"), Currency: new("AED"), Rank: new(2)}}
	in.Text = sealing.ResponseText{CounterpartyReason: &reason, Notes: new("Call with the client.")}
	got, replayed, err := e.record("award", in)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, "won", tenderState(t, e.tender), "a favourable award moves a Submitted Tender to Won (§7.4.18 step 8)")
	assert.Equal(t, "awarded", respStageState(t, award), "the post_bid_award Stage moves to awarded")
	assert.Equal(t, reason, *got.Text.CounterpartyReason)
	assert.Equal(t, "Rival LLC", got.Competitors[0].Name)
	assert.Equal(t, "2500000.50", *got.ContractValue)
	require.NotNil(t, got.WorkflowCompletion)
	assert.Equal(t, "completed", *got.WorkflowCompletion, "the receive task was answered (§7.4.18 step 13)")
	require.Len(t, e.engine.calls, 1)
	assert.Equal(t, e.id.UserID, e.engine.calls[0].caller, "with the recorder's identity")
	assert.Equal(t, "response-answer-"+got.ID.String(), e.engine.calls[0].key)
	assert.Equal(t, instance, e.engine.calls[0].instance)
	assert.Equal(t, "AwaitAward", e.engine.calls[0].node)
	assert.Equal(t, "favourable", e.engine.calls[0].vars["outcome"])
	assert.Subset(t, outboxTypes(t, e.tender.String()), []string{"TenderSubmissionResponseReceived", "TenderWon"})
	types := entryTypes(t, e.tender)
	assert.Equal(t, []string{"TenderMoved", "StageMoved", "CounterpartyResponseRecorded"}, types[len(types)-3:])

	again, replayed, err := e.record("award", in)
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first response")
	assert.Equal(t, got.ID, again.ID)
	assert.Len(t, e.engine.calls, 1, "the replay posts no second answer")

	_, _, err = e.record("award-2", respAward(false))
	assert.Equal(t, "RESPONSE_NOT_ALLOWED_IN_STATE", codeName(t, err), "an unfavourable award on a Won Tender is refused (§7.4.18 step 3)")
	other, _, err := e.record("award-3", respAward(true))
	require.NoError(t, err, "a second favourable award on a Won Tender is a fact and moves nothing")
	assert.Equal(t, "won", tenderState(t, e.tender))
	assert.Equal(t, "none", *other.WorkflowCompletion, "no node of a live instance waits for it now")

	row := admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender)
	var n int
	require.NoError(t, row.Scan(&n))
	assert.Equal(t, 2, n)
	_, err = admin(t).Exec(context.Background(), `UPDATE counterparty_response SET reason_category = 'x' WHERE id = $1`, got.ID)
	require.ErrorContains(t, err, "immutable table", "a response stays as recorded")
	_, err = admin(t).Exec(context.Background(), `UPDATE counterparty_response SET workflow_completion = 'failed' WHERE id = $1`, got.ID)
	require.ErrorContains(t, err, "immutable table", "the outside answer is recorded once")
}

func TestRecordUnfavourableAwardLosesAndCancelsTheOtherStages(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	other := insertStage(t, e.id.TenantID, e.tender, "generic", false)

	got, _, err := e.record("lost", respAward(false))
	require.NoError(t, err)
	assert.Equal(t, "lost", tenderState(t, e.tender))
	assert.Equal(t, "not_awarded", respStageState(t, award))
	assert.Equal(t, "cancelled", respStageState(t, other), "a move to Lost cancels the other live Stages")
	assert.Equal(t, "none", *got.WorkflowCompletion, "the instance's node does not wait for an award")
	assert.Subset(t, outboxTypes(t, e.tender.String()), []string{"TenderLost", "TenderSubmissionResponseReceived"})

	_, _, err = e.record("late", respAward(false))
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "§7.4.18 step 1")
}

func TestRecordAwardWithoutAStageMovesOnlyTheTender(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	_, _, err := e.record("won", respAward(true))
	require.NoError(t, err)
	assert.Equal(t, "won", tenderState(t, e.tender))
}

func TestRecordQualificationResults(t *testing.T) {
	e := newRespEnv(t)
	prequal := insertStage(t, e.id.TenantID, e.tender, "prequalification", false)
	yes := true
	_, _, err := e.record("q-yes", svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: &yes})
	require.NoError(t, err)
	assert.Equal(t, "qualified", respStageState(t, prequal), "a favourable result moves the Stage and leaves the Tender in Assessing (§7.4.18 step 7)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	n := newRespEnv(t)
	prequal = insertStage(t, n.id.TenantID, n.tender, "prequalification", false)
	no := false
	got, _, err := n.record("q-no", svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: &no})
	require.NoError(t, err)
	assert.Equal(t, "not_qualified", respStageState(t, prequal))
	assert.Equal(t, "lost", tenderState(t, n.tender))
	assert.Equal(t, "none", *got.WorkflowCompletion)
	assert.Subset(t, outboxTypes(t, n.tender.String()), []string{"TenderLost"})
}

func TestRecordRefusals(t *testing.T) {
	e := newRespEnv(t)
	missing := uuid.New()
	tests := []struct {
		name string
		in   svcseal.ResponseInput
		code string
	}{
		{"an award on an Assessing Tender", respAward(true), "RESPONSE_NOT_ALLOWED_IN_STATE"},
		{"a validity request outside Submitted", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-01-01")}, "RESPONSE_NOT_ALLOWED_IN_STATE"},
		{"a favourable value on an EOI reply", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, Favourable: new(true)}, "RESPONSE_FIELDS_INVALID"},
		{"an award without its date", svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award")}, "RESPONSE_FIELDS_INVALID"},
		{"a value without a currency", svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
			AwardedOn: new("2026-12-03"), ContractValue: new("10.00")}, "RESPONSE_FIELDS_INVALID"},
		{"a bad reason category", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, ReasonCategory: new("Not A Token")}, "REASON_CATEGORY_INVALID"},
		{"an unknown submission", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, SubmissionID: &missing}, "SUBMISSION_REFERENCE_INVALID"},
		{"an unknown document", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, DocumentVersionID: &missing}, "DOCUMENT_REFERENCE_INVALID"},
	}
	for i, tt := range tests {
		_, _, err := e.record("refused-"+string(rune('a'+i)), tt.in)
		assert.Equal(t, tt.code, codeName(t, err), tt.name)
	}
	var count int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&count))
	assert.Zero(t, count, "a refused response writes nothing")

	bd := e.id
	bd.Roles = []string{"tender_member"}
	_, _, err := e.svc.Record(e.ctx, bd, &write.Key{Value: "role", Fingerprint: "role"}, e.tender, svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, ReceivedAt: time.Now()})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))

	ok, _, err := e.record("eoi", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply})
	require.NoError(t, err)
	assert.Equal(t, "none", *ok.WorkflowCompletion, "a kind the profile maps to no node completes nothing")
}

func TestRecordFailedOutsideAnswerWritesAFailureRecord(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	e.engine.err = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_WAITING"}

	got, _, err := e.record("failed", respAward(true))
	require.NoError(t, err, "the recorded response stands whatever the engine did (§7.4.18 step 15)")
	assert.Equal(t, "failed", *got.WorkflowCompletion)
	assert.Equal(t, "won", tenderState(t, e.tender))
	var op, code string
	var inputs []byte
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT operation, error_code, inputs::text::bytea FROM terminal_failure WHERE tender_id = $1`, e.tender).Scan(&op, &code, &inputs))
	assert.Equal(t, "response_receive_completion", op)
	assert.Equal(t, "NOT_WAITING", code)
	assert.Contains(t, string(inputs), got.ID.String())
}

func TestCorrectResponse(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	before := len(entryTypes(t, e.tender))

	fixed := respAward(true)
	fixed.ContractValue, fixed.ReasonCategory = new("2600000.00"), new("best_value")
	got, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
	require.NoError(t, err)
	assert.Equal(t, first.ID, *got.SupersedesID)
	assert.Equal(t, sealing.ResponseAward, got.Kind, "a correction takes the kind of the response it supersedes")
	assert.Equal(t, "2600000.00", *got.ContractValue)
	assert.Nil(t, got.WorkflowCompletion, "a correction completes no workflow task (§7.4.19 step 8)")
	assert.Equal(t, "won", tenderState(t, e.tender))
	after := entryTypes(t, e.tender)
	assert.Equal(t, []string{"CounterpartyResponseRecorded"}, after[before:], "a correction moves nothing")
	old, err := e.svc.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.True(t, old.Superseded)

	_, _, err = e.correct("fix-2", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
	assert.Equal(t, "RESPONSE_ALREADY_SUPERSEDED", codeName(t, err), "§7.4.19 step 2")
	unfav := sealing.ResponseKind("award")
	_, _, err = e.correct("fix-3", got.ID, svcseal.CorrectInput{ResponseInput: respAward(true), SameKind: &unfav, SameFavourable: new(false)})
	assert.Equal(t, "SUPERSEDE_MISMATCH", codeName(t, err), "the favourable value cannot change (§7.4.19 step 3)")
	_, _, err = e.correct("fix-4", got.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{AwardKind: new("letter_of_award")}})
	assert.Equal(t, "RESPONSE_FIELDS_INVALID", codeName(t, err), "a correction states the fields in full")
	_, _, err = e.correct("fix-5", uuid.New(), svcseal.CorrectInput{ResponseInput: fixed})
	assert.Equal(t, "RESPONSE_NOT_FOUND", codeName(t, err))

	closed := newRespEnv(t, "active", "submitted")
	lost, _, err := closed.record("lost", respAward(false))
	require.NoError(t, err)
	fix := respAward(false)
	fix.ReasonCategory = new("price")
	corrected, _, err := closed.correct("fix-lost", lost.ID, svcseal.CorrectInput{ResponseInput: fix})
	require.NoError(t, err, "a correction runs on a closed Tender, with no state check")
	assert.Equal(t, "lost", tenderState(t, closed.tender))
	assert.Equal(t, "price", *corrected.ReasonCategory)
}

func TestListAndGetResponses(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	received := time.Now().UTC().Truncate(time.Second)
	first, _, err := e.record("one", svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict, ReceivedAt: received.Add(-2 * time.Hour),
		Text: sealing.ResponseText{Notes: new("verdict note")}})
	require.NoError(t, err)
	fixed, _, err := e.correct("two", first.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{ReceivedAt: received.Add(-time.Hour)}})
	require.NoError(t, err)
	third, _, err := e.record("three", svcseal.ResponseInput{Kind: sealing.ResponseRevisedOfferRequestKind, ReceivedAt: received})
	require.NoError(t, err)

	page, more, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 2, "the superseded response is hidden")
	assert.Equal(t, []uuid.UUID{third.ID, fixed.ID}, []uuid.UUID{page[0].ID, page[1].ID}, "newest received first")

	all, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10, IncludeSuperseded: true})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.True(t, all[2].Superseded)
	assert.Equal(t, "verdict note", *all[2].Text.Notes, "the texts are decrypted in the list")

	kind := sealing.ResponseClientVerdict
	byKind, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10, IncludeSuperseded: true, Kind: &kind})
	require.NoError(t, err)
	assert.Len(t, byKind, 2)

	paged, more, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 1, IncludeSuperseded: true})
	require.NoError(t, err)
	assert.True(t, more)
	next, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 5, IncludeSuperseded: true, After: &paged[0].Response})
	require.NoError(t, err)
	assert.Len(t, next, 2, "the cursor continues after the last response of the page")

	got, err := e.svc.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.Equal(t, "verdict note", *got.Text.Notes)
	_, err = e.svc.Get(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "RESPONSE_NOT_FOUND", codeName(t, err))
	elsewhere := newRespEnv(t)
	_, err = elsewhere.svc.Get(elsewhere.ctx, elsewhere.id, elsewhere.tender, first.ID)
	assert.Equal(t, "RESPONSE_NOT_FOUND", codeName(t, err), "another tenant's response is not found")
}

func TestRecordRepeatsTheStateCheckUnderTheTenderLock(t *testing.T) {
	tests := []struct {
		name  string
		state string
		code  string
	}{
		{"a Tender closed before the lock", "lost", "TENDER_CLOSED"},
		{"a Tender moved to a state the kind does not allow", "on_hold", "RESPONSE_NOT_ALLOWED_IN_STATE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRespEnv(t, "active", "submitted")
			e.lock.before = func() {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, tt.state)
				require.NoError(t, err)
			}

			_, _, err := e.record("late", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-01-01")})
			assert.Equal(t, tt.code, codeName(t, err), "the check passed before the lock and fails under it (§7.4.18)")
			assert.Equal(t, 1, e.lock.locks, "the refusal came from the one locked transaction")
			var count int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&count))
			assert.Zero(t, count, "a refused response writes nothing")
		})
	}
}

func TestCorrectOfAResponseSupersededBeforeTheInsertIsRefused(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	fix := respAward(true)
	fix.ReasonCategory = new("best_value")
	e.lock.before = func() {
		_, _, err := e.correct("rival", first.ID, svcseal.CorrectInput{ResponseInput: fix})
		require.NoError(t, err, "a second writer corrects the same response and commits first")
	}

	_, _, err = e.correct("late", first.ID, svcseal.CorrectInput{ResponseInput: fix})
	assert.Equal(t, "RESPONSE_ALREADY_SUPERSEDED", codeName(t, err), "the unique index refuses the second correction (§7.4.19)")
	var corrections int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE supersedes_response_id = $1`, first.ID).Scan(&corrections))
	assert.Equal(t, 1, corrections, "only the rival's correction stands")
}

// eventRecipients reads the recipients the Tender's event of the type carries.
func eventRecipients(t *testing.T, tender uuid.UUID, eventType string) []map[string]string {
	t.Helper()
	var raw []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' -> 'recipients')::text::bytea FROM outbox_events
		WHERE ordering_key = $1 AND event_type = $2`, tender.String(), eventType).Scan(&raw))
	var out []map[string]string
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestResponseEventRecipients(t *testing.T) {
	owner, contributor, bdOwner := uuid.New(), uuid.New(), uuid.New()
	dept := func(id uuid.UUID) map[string]string {
		return map[string]string{"kind": "department", "id": id.String()}
	}
	user := func(id uuid.UUID) map[string]string { return map[string]string{"kind": "user", "id": id.String()} }
	tests := []struct {
		name       string
		restricted bool
		bdOwner    *uuid.UUID
		want       func(issuer uuid.UUID) []map[string]string
	}{
		{"an ordinary Tender names the working departments and the issuer", false, nil, func(issuer uuid.UUID) []map[string]string {
			return []map[string]string{dept(owner), dept(contributor), user(issuer)}
		}},
		{"a restricted Tender names the issuer and the business-development owner only", true, &bdOwner, func(issuer uuid.UUID) []map[string]string {
			return []map[string]string{user(issuer), user(bdOwner)}
		}},
		{"a restricted Tender with no business-development owner names the issuer", true, nil, func(issuer uuid.UUID) []map[string]string {
			return []map[string]string{user(issuer)}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRespEnv(t)
			stage := insertStage(t, e.id.TenantID, e.tender, "bid_preparation", false)
			_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
				eligibility, owning_department_id, contributing_department_ids) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5, $6)`,
				uuid.New(), e.id.TenantID, e.tender, stage, owner, []uuid.UUID{contributor})
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2, bd_owner_user_id = $3 WHERE id = $1`, e.tender, tt.restricted, tt.bdOwner)
			require.NoError(t, err)

			_, _, err = e.record("recipients", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply})
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want(e.id.UserID), eventRecipients(t, e.tender, "TenderSubmissionResponseReceived"), "§6.2.4.3")
		})
	}
}

// answerAbsorbed is why a failure of the outside answer is not returned: the recorded response stands and the answer
// is marked failed, with a failure record for repair (§7.4.18 step 15).
const answerAbsorbed = "the outside answer follows the committed response"

func TestRecordingAResponseReturnsEveryStoreAndPeerFailure(t *testing.T) {
	absorbed := map[string]string{
		"Engine.CompleteNode": answerAbsorbed, "Reader.Instance": answerAbsorbed, "Failures.Record": answerAbsorbed,
		"Profiles.Latest": answerAbsorbed, "Moves.LiveInstances": answerAbsorbed, "Tx.RunInTx#3": answerAbsorbed,
		"Store.SetWorkflowCompletion": answerAbsorbed, "TenderStore.Stages": answerAbsorbed,
	}
	t.Run("a favourable award that answers the workflow", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f, "active", "submitted")
			award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
			var instance uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
			e.engine.live[instance] = []string{"AwaitAward"}
			in := respAward(true)
			in.Competitors = []sealing.Competitor{{Name: "Rival LLC", Price: new("2900000.00"), Currency: new("AED"), Rank: new(2)}}
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("award", in)
				return err
			}}
		}, absorbed, nil)
	})
	t.Run("an unfavourable award on a Tender with other Stages", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f, "active", "submitted")
			insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
			insertStage(t, e.id.TenantID, e.tender, "generic", false)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("lost", respAward(false))
				return err
			}}
		}, absorbed, nil)
	})
	t.Run("a validity extension request", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f, "active", "submitted")
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("v", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-12-31")})
				return err
			}}
		}, absorbed, nil)
	})
	t.Run("a qualification result", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f)
			insertStage(t, e.id.TenantID, e.tender, "prequalification", false)
			document := insertDocumentVersion(t, e.id.TenantID, e.tender)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("q", svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: new(true),
					DocumentVersionID: &document, Text: sealing.ResponseText{Notes: new("Called the client.")}})
				return err
			}}
		}, absorbed, nil)
	})
}

func TestCorrectingAndReadingResponsesReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newRespEnvWith(t, f, "active", "submitted")
		first, _, err := e.record("first", respAward(true))
		require.NoError(t, err)
		fixed := respAward(true)
		fixed.ContractValue = new("2600000.00")
		fixed.Text = sealing.ResponseText{Notes: new("Corrected after the client's call.")}
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			got, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
			if err != nil {
				return err
			}
			if _, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID); err != nil {
				return err
			}
			_, _, err = e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10})
			return err
		}}
	}, nil, nil)
}
