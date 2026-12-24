//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// fxEffects is the Commercial side of the security effects over the app role, which the sealing services call in their
// own transaction.
func fxEffects(t *testing.T) *svccomm.Securities {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	return svccomm.NewSecurities(svccomm.SecurityDeps{Tx: postgres.NewTransactor(pool), Store: pgcomm.NewStore(pool), Evidence: pgevidence.NewLog()})
}

// fxPath is the moves the trigger allows from requested to a status.
var fxPath = map[string][]string{
	"requested": nil, "received": {"received"}, "submitted": {"received", "submitted"},
	"extended": {"received", "extension_requested", "extended"}, "released": {"received", "released"},
}

// fxSecurity inserts a record of the Tender and moves it to the status. An empty validUntil is NULL.
func fxSecurity(t *testing.T, tenant, tender uuid.UUID, kind, status, validUntil string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO security_record (id, tenant_id, tender_id, kind) VALUES ($1, $2, $3, $4::security_kind)`,
		id, tenant, tender, kind)
	require.NoError(t, err)
	for _, to := range fxPath[status] {
		_, err = admin(t).Exec(context.Background(), `UPDATE security_record SET status = $2::security_status,
			valid_until = COALESCE(NULLIF($3, '')::date, valid_until) WHERE id = $1`, id, to, validUntil)
		require.NoError(t, err)
	}
	return id
}

type fxRow struct {
	Kind, Status           string
	ValidUntil, DueOn, End *string
	Amount, Currency       *string
	ReleaseDue             bool
}

func fxRead(t *testing.T, id uuid.UUID) fxRow {
	t.Helper()
	var r fxRow
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT kind::text, status::text, valid_until::text, due_on::text, required_until::text,
		amount::text, currency::text, release_due FROM security_record WHERE id = $1`, id).Scan(&r.Kind, &r.Status, &r.ValidUntil, &r.DueOn, &r.End,
		&r.Amount, &r.Currency, &r.ReleaseDue))
	return r
}

// fxMoves reads the Tender's SecurityRecordMoved entries as from, to and kind, in chain order.
func fxMoves(t *testing.T, tender uuid.UUID) [][3]*string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload->>'from_state', payload->>'to_state', payload->>'kind' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'SecurityRecordMoved' ORDER BY seq`, tender)
	require.NoError(t, err)
	defer rows.Close()
	var out [][3]*string
	for rows.Next() {
		var m [3]*string
		require.NoError(t, rows.Scan(&m[0], &m[1], &m[2]))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

func fxCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// fxBonds are one bid bond per case of §7.6.5 step 2 on a Tender whose offer validity moves from 2027-03-01 to 2027-03-15.
type fxBonds struct {
	received, submitted, extendedBefore, extendedOnTheDate, laterEnd, requested, released, performance uuid.UUID
}

func fxMakeBonds(t *testing.T, tenant, tender uuid.UUID) fxBonds {
	t.Helper()
	return fxBonds{
		received:          fxSecurity(t, tenant, tender, "bid_bond", "received", "2027-03-10"),
		submitted:         fxSecurity(t, tenant, tender, "bid_bond", "submitted", "2027-03-14"),
		extendedBefore:    fxSecurity(t, tenant, tender, "bid_bond", "extended", "2027-03-12"),
		extendedOnTheDate: fxSecurity(t, tenant, tender, "bid_bond", "extended", "2027-03-15"),
		laterEnd:          fxSecurity(t, tenant, tender, "bid_bond", "received", "2027-06-01"),
		requested:         fxSecurity(t, tenant, tender, "bid_bond", "requested", ""),
		released:          fxSecurity(t, tenant, tender, "bid_bond", "released", "2027-03-02"),
		performance:       fxSecurity(t, tenant, tender, "performance_bond", "received", "2027-03-02"),
	}
}

// fxExtensionRequest records the client's request and the Tender's current validity end.
func fxExtensionRequest(t *testing.T, e *decisionEnv) uuid.UUID {
	t.Helper()
	setTenderState(t, e.tender, "submitted")
	request := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id,
		requested_valid_until) VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-03-15')`, request, e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2027-03-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	return request
}

func fxAssertExtended(t *testing.T, tender uuid.UUID, b fxBonds) {
	t.Helper()
	moved := map[uuid.UUID]string{b.received: "received", b.submitted: "submitted", b.extendedBefore: "extended"}
	for id, from := range moved {
		got := fxRead(t, id)
		assert.Equal(t, "extension_requested", got.Status, "a bond ending before the new date asks for an extension (§7.6.5 step 2) from "+from)
	}
	assert.Equal(t, "2027-03-10", *fxRead(t, b.received).ValidUntil, "a security's own validity end does not move (§7.6.5 step 4)")
	for name, id := range map[string]uuid.UUID{"a bond ending on the new date": b.extendedOnTheDate, "a bond ending later": b.laterEnd} {
		assert.NotEqual(t, "extension_requested", fxRead(t, id).Status, name)
	}
	assert.Equal(t, "requested", fxRead(t, b.requested).Status, "a bond with no instrument is left")
	assert.Equal(t, "released", fxRead(t, b.released).Status)
	assert.Equal(t, "received", fxRead(t, b.performance).Status, "only bid bonds are moved")

	var from []string
	for _, m := range fxMoves(t, tender) {
		assert.Equal(t, "extension_requested", *m[1])
		assert.Equal(t, "bid_bond", *m[2])
		from = append(from, *m[0])
	}
	assert.ElementsMatch(t, []string{"received", "submitted", "extended"}, from, "one SecurityRecordMoved per bond, with the status it left")
}

func TestFxAcceptedValidityExtensionAsksFinanceToExtendTheBonds(t *testing.T) {
	e := newDecisionEnv(t, "")
	e.svc.WithSecurities(fxEffects(t))
	request := fxExtensionRequest(t, e)
	bonds := fxMakeBonds(t, e.id.TenantID, e.tender)

	_, _, err := e.take("fx-accept", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &request})
	require.NoError(t, err)

	fxAssertExtended(t, e.tender, bonds)
}

func TestFxApprovedValidityExtensionAsksFinanceToExtendTheBonds(t *testing.T) {
	e := newDecisionEnv(t, `{"validity_extension":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	e.svc.WithSecurities(fxEffects(t))
	request := fxExtensionRequest(t, e)
	bonds := fxMakeBonds(t, e.id.TenantID, e.tender)
	d, _, err := e.take("fx-await", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &request})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, d.State)
	assert.Equal(t, "received", fxRead(t, bonds.received).Status, "nothing moves until the last approval seals")

	got, err := e.approve(e.approver(nil, identity.LevelApprover), "fx-approve", d, nil)
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionSealed, got.State)

	fxAssertExtended(t, e.tender, bonds)
}

func TestFxRefusedValidityExtensionChangesNoBond(t *testing.T) {
	e := newDecisionEnv(t, "")
	e.svc.WithSecurities(fxEffects(t))
	request := fxExtensionRequest(t, e)
	bonds := fxMakeBonds(t, e.id.TenantID, e.tender)

	_, _, err := e.take("fx-refuse", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "refuse", ResponseID: &request})
	require.NoError(t, err)

	assert.Equal(t, "received", fxRead(t, bonds.received).Status)
	assert.Equal(t, "submitted", fxRead(t, bonds.submitted).Status)
	assert.Empty(t, fxMoves(t, e.tender))
}

// fxAward is a favourable letter of award with the post-award requirements the key information would state.
func fxAwardEnv(t *testing.T, reqs []documents.PostAwardRequirement) *respEnv {
	t.Helper()
	e := newRespEnv(t, "active", "submitted")
	insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	reader := documentsmocks.NewMockPostAwardReader(gomock.NewController(t))
	reader.EXPECT().PostAwardRequirements(gomock.Any(), e.id.TenantID, e.tender).Return(reqs, nil).AnyTimes()
	e.svc.WithSecurities(fxEffects(t), reader)
	return e
}

func fxDays(n int) *int { return &n }

func fxRequirements() []documents.PostAwardRequirement {
	return []documents.PostAwardRequirement{
		{Kind: "performance_bond", Amount: new("250000.00"), Currency: new("AED"), DueDays: fxDays(28), RequiredUntil: new("2028-12-31")},
		{Kind: "advance_payment_guarantee", Amount: new("100000.00"), Currency: new("AED"), DueDays: fxDays(14)},
		{Kind: "insurance_certificate"},
	}
}

// fxPostAward reads the Tender's requested post-award records by kind.
func fxPostAward(t *testing.T, tender uuid.UUID) map[string]fxRow {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT id FROM security_record WHERE tender_id = $1 AND kind <> 'bid_bond' AND status = 'requested'
		ORDER BY kind, id`, tender)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]fxRow{}
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		r := fxRead(t, id)
		out[r.Kind] = r
	}
	require.NoError(t, rows.Err())
	return out
}

func TestFxLetterOfAwardMakesThePostAwardRecordsAndMarksTheBondsOnce(t *testing.T) {
	e := fxAwardEnv(t, fxRequirements())
	open := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-03-10")
	waiting := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "requested", "")
	done := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "released", "2027-03-02")
	held := fxSecurity(t, e.id.TenantID, e.tender, "performance_bond", "received", "2027-03-02")

	first, _, err := e.record("fx-loa-1", respAward(true))
	require.NoError(t, err)

	post := fxPostAward(t, e.tender)
	require.Len(t, post, 3)
	perf := post["performance_bond"]
	assert.Equal(t, "2026-12-31", *perf.DueOn, "the award date 2026-12-03 and 28 days (§7.6.6 step 2)")
	assert.Equal(t, "2028-12-31", *perf.End, "the contractual period end goes into required_until")
	assert.Equal(t, "250000.00", *perf.Amount)
	assert.Equal(t, "AED", *perf.Currency)
	assert.Equal(t, "2026-12-17", *post["advance_payment_guarantee"].DueOn)
	ins := post["insurance_certificate"]
	assert.Nil(t, ins.DueOn)
	assert.Nil(t, ins.Amount)
	assert.False(t, perf.ReleaseDue, "a post-award record is not marked for release")

	assert.True(t, fxRead(t, open).ReleaseDue, "every live bid bond is marked for release (§7.6.6 step 4)")
	assert.True(t, fxRead(t, waiting).ReleaseDue)
	assert.Equal(t, "received", fxRead(t, open).Status, "the mark is a flag, the status stays (§7.6.6 step 7)")
	assert.False(t, fxRead(t, done).ReleaseDue, "a released bond is left alone")
	assert.False(t, fxRead(t, held).ReleaseDue, "only bid bonds are marked")

	moves := fxMoves(t, e.tender)
	require.Len(t, moves, 3, "one SecurityRecordMoved per record and none for the mark")
	for _, m := range moves {
		assert.Nil(t, m[0], "the move is from none")
		assert.Equal(t, "requested", *m[1])
	}

	// A letter of award that follows the first makes no further record and marks no further bond.
	later := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-04-10")
	_, _, err = e.correct("fx-loa-fix", first.ID, svcseal.CorrectInput{ResponseInput: respAward(true)})
	require.NoError(t, err)
	_, _, err = e.record("fx-loa-2", respAward(true))
	require.NoError(t, err)

	assert.Equal(t, 4, fxCount(t, `SELECT count(*) FROM security_record WHERE tender_id = $1 AND kind <> 'bid_bond'`, e.tender),
		"the superseding and the second letter of award insert no record: three post-award records and the performance bond made above")
	assert.Len(t, fxMoves(t, e.tender), 3)
	assert.False(t, fxRead(t, later).ReleaseDue, "a bond made after the first award is not marked by a later letter of award")
}

func TestFxLetterOfAwardAfterALetterOfIntentMakesTheRecords(t *testing.T) {
	e := fxAwardEnv(t, fxRequirements())
	bond := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-03-10")
	intent := respAward(true)
	intent.AwardKind = new("letter_of_intent")

	_, _, err := e.record("fx-loi", intent)
	require.NoError(t, err)
	assert.Empty(t, fxPostAward(t, e.tender), "a letter of intent creates no record (§7.6.6 step 5)")
	assert.False(t, fxRead(t, bond).ReleaseDue, "and marks no bond")
	assert.Empty(t, fxMoves(t, e.tender))

	_, _, err = e.record("fx-loa", respAward(true))
	require.NoError(t, err)
	assert.Len(t, fxPostAward(t, e.tender), 3)
	assert.True(t, fxRead(t, bond).ReleaseDue)
}

func TestFxCorrectionIntoTheFirstLetterOfAwardMakesTheRecordsAndMarksTheBonds(t *testing.T) {
	e := fxAwardEnv(t, fxRequirements())
	api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Responses: e.svc}))
	bond := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-03-10")
	intent := respAward(true)
	intent.AwardKind = new("letter_of_intent")
	first, _, err := e.record("fx-loi", intent)
	require.NoError(t, err)
	require.False(t, fxRead(t, bond).ReleaseDue)

	api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+e.tender.String()+"/counterparty-responses/"+first.ID.String()+"/correction",
		map[string]any{"received_at": sentAt(t, 10), "award_kind": "letter_of_award", "awarded_on": "2026-12-03", "contract_value": "2500000.50",
			"currency": "AED"}).ok(t, http.StatusCreated)

	assert.Len(t, fxPostAward(t, e.tender), 3)
	assert.True(t, fxRead(t, bond).ReleaseDue)
}

func TestFxLetterOfAwardWithNoRequirementStillMarksTheBonds(t *testing.T) {
	e := fxAwardEnv(t, nil)
	bond := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "submitted", "2027-03-10")

	_, _, err := e.record("fx-loa", respAward(true))
	require.NoError(t, err)

	assert.Empty(t, fxPostAward(t, e.tender))
	assert.True(t, fxRead(t, bond).ReleaseDue)
}

func TestFxUnfavourableAwardMakesNothing(t *testing.T) {
	e := fxAwardEnv(t, fxRequirements())
	bond := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-03-10")

	_, _, err := e.record("fx-lost", respAward(false))
	require.NoError(t, err)

	assert.Empty(t, fxPostAward(t, e.tender))
	assert.False(t, fxRead(t, bond).ReleaseDue, "a loss marks the bonds through the closing effects, not here (§7.6.15 step 4)")
}

func TestFxFailedPostAwardRecordRollsTheResponseBack(t *testing.T) {
	e := fxAwardEnv(t, []documents.PostAwardRequirement{{Kind: "performance_bond"}, {Kind: "surety"}})
	bond := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-03-10")

	_, _, err := e.record("fx-bad", respAward(true))

	require.Error(t, err)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "the Tender does not move")
	assert.Zero(t, fxCount(t, `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender))
	assert.Empty(t, fxPostAward(t, e.tender))
	assert.Empty(t, fxMoves(t, e.tender))
	assert.False(t, fxRead(t, bond).ReleaseDue)
}

func TestFxCorrectionIntoALetterOfAwardWithAFailedPostAwardRecordRollsTheCorrectionBack(t *testing.T) {
	e := fxAwardEnv(t, []documents.PostAwardRequirement{{Kind: "performance_bond"}, {Kind: "surety"}})
	bond := fxSecurity(t, e.id.TenantID, e.tender, "bid_bond", "received", "2027-03-10")
	intent := respAward(true)
	intent.AwardKind = new("letter_of_intent")
	first, _, err := e.record("fx-corr-loi", intent)
	require.NoError(t, err, "a letter of intent reads no requirement")

	_, _, err = e.correct("fx-corr-bad", first.ID, svcseal.CorrectInput{ResponseInput: respAward(true)})

	require.Error(t, err)
	assert.Equal(t, 1, fxCount(t, `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender), "the correction is not kept")
	assert.Zero(t, fxCount(t, `SELECT count(*) FROM counterparty_response WHERE supersedes_response_id = $1`, first.ID))
	assert.Equal(t, "won", tenderState(t, e.tender), "the Tender stays where the letter of intent left it")
	assert.Empty(t, fxPostAward(t, e.tender))
	assert.Empty(t, fxMoves(t, e.tender))
	assert.False(t, fxRead(t, bond).ReleaseDue)
}
