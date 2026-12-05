//go:build integration

package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// twoSlotBid takes a bid decision waiting for the engineering approver and the board.
func twoSlotBid(t *testing.T) (*decisionEnv, svcseal.Decision) {
	t.Helper()
	return twoSlotBidWith(t, nil)
}

func twoSlotBidWith(t *testing.T, f *faults) (*decisionEnv, svcseal.Decision) {
	t.Helper()
	e := newDecisionEnvWith(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`, f)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`, e.id.TenantID,
		`[{"decision_kind":"bid","min_risk_score":0,"approver_role":"board"}]`)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Len(t, d.Slots, 2)
	return e, d
}

func insertRiskProfile(t *testing.T, tenant, tender uuid.UUID, score string) uuid.UUID {
	t.Helper()
	kti, id := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
		VALUES ($1, $2, $3, 1, 'v7', 'vault:v1:e30=')`, kti, tenant, tender)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO risk_profile (id, tenant_id, tender_id, version_no, kti_version_id, rule_version,
		score, factors, recommend_bid, inputs) VALUES ($1, $2, $3, 1, $4, 'r1', $5, '[]', true, '{}')`, id, tenant, tender, kti, score)
	require.NoError(t, err)
	return id
}

func (e *decisionEnv) approver(roles []string, level identity.Level) identity.Identity {
	return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: append(roles, identity.RoleTenderAdmin),
		AuthTime:    time.Now().UTC().Format(time.RFC3339),
		Departments: map[uuid.UUID]identity.Level{engDept: level}}
}

func (e *decisionEnv) approve(id identity.Identity, key string, d svcseal.Decision, slot *uuid.UUID) (svcseal.Decision, error) {
	got, _, err := e.svc.Approve(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, d.ID, slot, d.RecordVersion)
	return got, err
}

func TestTheLastApprovalSealsTheDecision(t *testing.T) {
	e, d := twoSlotBid(t)
	eng := e.approver(nil, identity.LevelApprover)
	board := e.approver([]string{"board"}, identity.LevelNone)

	got, err := e.approve(eng, "a1", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State, "an approval that leaves a slot open seals nothing (§7.4.6 step 13)")
	assert.Equal(t, eng.UserID, *got.Slots[0].ApprovedBy, "the higher level fills the reviewer slot")
	assert.Equal(t, 0, e.keys.signs)
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	got, err = e.approve(board, "a2", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State, "the last slot seals (§7.4.6 step 12)")
	require.NotNil(t, got.CanonicalHash)
	assert.Equal(t, 1, e.keys.signs)
	assert.Equal(t, "active", tenderState(t, e.tender), "the seal applies the bid's effects")
	assert.Equal(t, []string{"DecisionRecorded", "DecisionApprovalFilled", "DecisionApprovalFilled", "TenderMoved"},
		entryTypes(t, e.tender)[len(entryTypes(t, e.tender))-4:])
	recorded := 0
	for _, ev := range outboxTypes(t, e.tender.String()) {
		if ev == "TenderDecisionRecorded" {
			recorded++
		}
	}
	assert.Equal(t, 2, recorded, "one event at taking and one at sealing (§6.2.4.1)")

	again, err := e.approve(board, "a2", d, nil)
	require.NoError(t, err, "a repeated key replays")
	assert.Equal(t, sealing.DecisionSealed, again.State)
	_, err = e.approve(board, "a3", d, nil)
	assert.Equal(t, "DECISION_NOT_AWAITING_APPROVAL", codeName(t, err))
}

func TestTheLastApprovalRunsTheStageTriggerCheck(t *testing.T) {
	e, d := twoSlotBid(t)
	e.svc.WithStageTriggers(stageTriggersOf(t, decisionTriggerProfile))

	_, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)
	require.NoError(t, err)
	assert.Empty(t, triggerNotices(t, e.tender), "an approval that leaves a slot open seals nothing")

	board := e.approver([]string{"board"}, identity.LevelNone)
	_, err = e.approve(board, "a2", d, nil)
	require.NoError(t, err)
	assert.Equal(t, []triggerNotice{{"post_bid_award", "decision", d.ID.String()}}, triggerNotices(t, e.tender),
		"the approval that seals the decision runs the check for its kind (§7.1.34 step 2)")

	_, err = e.approve(board, "a2", d, nil)
	require.NoError(t, err)
	assert.Len(t, triggerNotices(t, e.tender), 1, "a replay of the sealing approval checks nothing")
}

func TestSealedApprovalRebuildsFromItsRow(t *testing.T) {
	e, d := twoSlotBid(t)
	e.svc.WithClock(func() time.Time { return subMicrosecond })
	eng := e.approver(nil, identity.LevelApprover)
	board := e.approver([]string{"board"}, identity.LevelNone)
	eng.AuthTime = subMicrosecond.Add(-time.Minute).Format(time.RFC3339Nano)
	board.AuthTime = subMicrosecond.Add(-2 * time.Minute).Format(time.RFC3339Nano)

	_, err := e.approve(eng, "a1", d, nil)
	require.NoError(t, err)
	got, err := e.approve(board, "a2", d, nil)
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionSealed, got.State)
	var risk sealing.RiskRef
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT version_no FROM risk_profile WHERE tender_id = $1`, e.tender).Scan(&risk.Version))
	requireSealRebuilds(t, e, got, &risk)
}

func TestApprovalRefusals(t *testing.T) {
	e, d := twoSlotBid(t)
	nobody := e.approver(nil, identity.LevelPreparator)
	_, err := e.approve(nobody, "r1", d, nil)
	assert.Equal(t, "NOT_AN_APPROVER", codeName(t, err), "a lower level matches no slot (§7.4.6 step 5)")
	board := e.approver([]string{"board"}, identity.LevelNone)
	_, err = e.approve(board, "r2", d, &d.Slots[0].ID)
	assert.Equal(t, "NOT_AN_APPROVER", codeName(t, err), "a named slot the caller does not match")

	eng := e.approver(nil, identity.LevelReviewer)
	_, err = e.approve(eng, "r3", d, &d.Slots[0].ID)
	require.NoError(t, err)
	other := e.approver(nil, identity.LevelApprover)
	_, err = e.approve(other, "r4", d, &d.Slots[0].ID)
	assert.Equal(t, "APPROVAL_SLOT_FILLED", codeName(t, err))

	stale := d
	stale.RecordVersion++
	_, err = e.approve(board, "r5", stale, nil)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "§7.4.6 step 4")
	noAuth := board
	noAuth.AuthTime = ""
	_, err = e.approve(noAuth, "r6", d, nil)
	assert.Equal(t, "FRESH_AUTHENTICATION_REQUIRED", codeName(t, err))
	_, _, err = e.svc.Approve(e.ctx, board, &write.Key{Value: "r7", Fingerprint: "r7"}, e.tender, uuid.New(), nil, 1)
	assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err))

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, err = e.approve(board, "r8", d, nil)
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err), "a held Tender's decision is never sealed (§7.4.6 step 9)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.True(t, got.Slots[1].Open(), "the slot stays open")
}

func TestApprovalWarnings(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"reviewer"},{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	e.id.Departments = map[uuid.UUID]identity.Level{engDept: identity.LevelApprover}
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)

	got, err := e.approve(e.id, "w1", d, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{sealing.WarnApproverIsDecider}, got.Slots[0].Warnings, "§7.4.6 step 7")
	got, err = e.approve(e.id, "w2", d, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{sealing.WarnSamePersonMultipleSlots, sealing.WarnApproverIsDecider}, got.Slots[1].Warnings)
	got, err = e.approve(e.id, "w3", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State, "the decider may fill every slot")
}

func TestTheLastApprovalAtTheLimitLeavesTheSlotOpen(t *testing.T) {
	e, d := twoSlotBid(t)
	_, err := e.approve(e.approver(nil, identity.LevelApprover), "l1", d, nil)
	require.NoError(t, err)
	zero := 0
	e.limit = &zero
	board := e.approver([]string{"board"}, identity.LevelNone)
	_, err = e.approve(board, "l2", d, nil)
	assert.Equal(t, "TENDER_LIMIT_REACHED", codeName(t, err), "§7.4.6 step 12")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)

	one := 1
	e.limit = &one
	got, err = e.approve(board, "l2", d, nil)
	require.NoError(t, err, "the same key runs again once the limit allows")
	assert.Equal(t, sealing.DecisionSealed, got.State)
}

func TestDecisionsWaitingOnMe(t *testing.T) {
	e, d := twoSlotBid(t)
	board := e.approver([]string{"board"}, identity.LevelNone)
	items, next, err := e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	require.Len(t, items, 1, "the board matches the limit's slot")
	assert.Equal(t, d.ID, items[0].DecisionID)
	assert.Equal(t, d.Slots[1].ID, items[0].SlotID)
	assert.Nil(t, next)
	n, err := e.svc.CountWaitingOnMe(e.ctx, board)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	eng := e.approver(nil, identity.LevelApprover)
	items, _, err = e.svc.WaitingOnMe(e.ctx, eng, nil, 10)
	require.NoError(t, err)
	require.Len(t, items, 1, "a higher level sees the reviewer slot")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	items, _, err = e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items, "a restricted Tender needs an approve grant (§7.4.8 step 3)")
	n, err = e.svc.CountWaitingOnMe(e.ctx, board)
	require.NoError(t, err)
	assert.Zero(t, n, "the count leaves restricted Tenders out (§7.4.8 step 7)")
	e.granted = map[uuid.UUID]bool{e.tender: true}
	items, _, err = e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	assert.Len(t, items, 1)

	_, err = e.approve(board, "x", d, nil)
	require.NoError(t, err)
	items, _, err = e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items, "a filled slot never appears (§7.4.8 step 5)")
}

func TestWaitingOnMePagesByTakenTimeAndSlot(t *testing.T) {
	e := newDecisionEnv(t, `{"withdraw":[{"department_id":"`+engDept.String()+`","role_level":"approver"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	d, _, err := e.take("w", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)
	eng := e.approver(nil, identity.LevelApprover)
	first, next, err := e.svc.WaitingOnMe(e.ctx, eng, nil, 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.NotNil(t, next)
	second, next, err := e.svc.WaitingOnMe(e.ctx, eng, next, 1)
	require.NoError(t, err)
	require.Len(t, second, 1)
	assert.Nil(t, next)
	assert.ElementsMatch(t, []uuid.UUID{d.Slots[0].ID, d.Slots[1].ID}, []uuid.UUID{first[0].SlotID, second[0].SlotID})
}

func TestTheLastApprovalMarksTheCitedDocumentVersions(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	cited := insertDocumentVersion(t, e.id.TenantID, e.tender)
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", InputRefs: []svcseal.InputRef{{Kind: "document_version", ID: cited}}})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, d.State)
	assert.False(t, documentCited(t, cited), "an awaiting decision cites nothing yet")

	got, err := e.approve(e.approver(nil, identity.LevelApprover), "cite", d, nil)
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionSealed, got.State)
	assert.True(t, documentCited(t, cited), "the seal marks the cited versions (§7.4.6 step 12)")
}

func TestApprovingReturnsEveryStoreAndPeerFailure(t *testing.T) {
	t.Run("a slot that leaves others open", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e, d := twoSlotBidWith(t, f)
			eng := e.approver(nil, identity.LevelApprover)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.approve(eng, "a1", d, nil)
				return err
			}}
		}, nil, nil)
	})
	t.Run("the last slot", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e, d := twoSlotBidWith(t, f)
			ten := 10
			e.limit = &ten
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)
			require.NoError(t, err)
			board := e.approver([]string{"board"}, identity.LevelNone)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.approve(board, "a2", d, nil)
				return err
			}}
		}, map[string]string{
			"steps.Task": completeStepAbsorbs, "steps.CompleteTask": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
			"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage": completeStepAbsorbs, "engine.OpenSteps": completeStepAbsorbs,
			"TenderStore.Stage": completeStepAbsorbs,
		}, nil)
	})
}

func TestApprovingAnAcceptedValidityExtensionMovesTheOfferValidity(t *testing.T) {
	setup := func(t *testing.T, f *faults) (*decisionEnv, svcseal.Decision) {
		e := newDecisionEnvWith(t, `{"validity_extension":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`, f)
		setTenderState(t, e.tender, "submitted")
		request := uuid.New()
		_, err := admin(t).Exec(context.Background(), `
			INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
			VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-05-20')`, request, e.id.TenantID, e.tender, uuid.New())
		require.NoError(t, err)
		d, _, err := e.take("v", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &request})
		require.NoError(t, err)
		require.Equal(t, sealing.DecisionAwaiting, d.State)
		return e, d
	}
	e, d := setup(t, nil)
	got, err := e.approve(e.approver(nil, identity.LevelApprover), "a", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State)
	var until time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT offer_valid_until FROM tender WHERE id = $1`, e.tender).Scan(&until))
	assert.Equal(t, time.Date(2027, 5, 20, 23, 59, 59, 0, time.UTC), until.UTC(), "the sealed acceptance extends the offer validity (§7.4.6 step 8)")

	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e, d := setup(t, f)
		approver := e.approver(nil, identity.LevelApprover)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, err := e.approve(approver, "a", d, nil)
			return err
		}}
	}, map[string]string{
		"steps.Task": completeStepAbsorbs, "steps.CompleteTask": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
		"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage": completeStepAbsorbs, "engine.OpenSteps": completeStepAbsorbs,
		"TenderStore.Stage": completeStepAbsorbs,
	}, nil)
}

func TestApprovalOfABidForASuspendedTenantIsRefused(t *testing.T) {
	e, d := twoSlotBid(t)
	_, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)
	require.NoError(t, err)
	e.inactive = true
	_, err = e.approve(e.approver([]string{"board"}, identity.LevelNone), "a2", d, nil)
	assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, err), "the last approval of a bid needs an active tenant (§7.4.6 step 8)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
}

func TestApprovalRacesTheDecisionRowChangesBeforeTheLock(t *testing.T) {
	t.Run("the author cancels the decision", func(t *testing.T) {
		e, d := twoSlotBid(t)
		eng := e.approver(nil, identity.LevelApprover)
		e.hook.before = func() {
			_, _, err := e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "cancel", Fingerprint: "cancel"}, e.tender, d.ID, d.RecordVersion)
			require.NoError(t, err)
		}
		_, err := e.approve(eng, "a1", d, nil)
		assert.Equal(t, "DECISION_NOT_AWAITING_APPROVAL", codeName(t, err), "the locked read finds the decision cancelled (§7.4.6 step 9)")
	})
	t.Run("another approver fills the same slot", func(t *testing.T) {
		e, d := twoSlotBid(t)
		eng, rival := e.approver(nil, identity.LevelApprover), e.approver(nil, identity.LevelApprover)
		e.hook.before = func() {
			_, err := e.approve(rival, "rival", d, &d.Slots[0].ID)
			require.NoError(t, err)
		}
		_, err := e.approve(eng, "a1", d, &d.Slots[0].ID)
		assert.Equal(t, "APPROVAL_SLOT_FILLED", codeName(t, err))
		got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
		require.NoError(t, err)
		assert.Equal(t, rival.UserID, *got.Slots[0].ApprovedBy, "the first approval stands")
	})
	t.Run("another approver fills a different slot", func(t *testing.T) {
		e, d := twoSlotBid(t)
		eng, board := e.approver(nil, identity.LevelApprover), e.approver([]string{"board"}, identity.LevelNone)
		e.hook.before = func() {
			_, err := e.approve(board, "board", d, nil)
			require.NoError(t, err)
		}
		got, err := e.approve(eng, "a1", d, nil)
		require.NoError(t, err, "the approval repeats from the read of the decision (§7.4.6 step 10)")
		assert.Equal(t, sealing.DecisionSealed, got.State, "it now fills the last open slot and seals")
	})
	t.Run("the slots keep changing", func(t *testing.T) {
		e := newDecisionEnv(t, `{"bid":[`+strings.Repeat(`{"department_id":"`+engDept.String()+`","role_level":"reviewer"},`, 4)+
			`{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
		d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		require.Len(t, d.Slots, 5)
		eng := e.approver(nil, identity.LevelApprover)
		var rival func()
		fills := 0
		rival = func() {
			fills++
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "rival-"+strings.Repeat("x", fills), d, nil)
			require.NoError(t, err)
			e.hook.before = rival
		}
		e.hook.before = rival
		last := d.Slots[0].ID
		for _, sl := range d.Slots {
			if sl.ID.String() > last.String() {
				last = sl.ID
			}
		}
		_, err = e.approve(eng, "a1", d, &last)
		assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "an approval repeats three times and then gives up")
		assert.Equal(t, 3, fills)
	})
}

func TestWaitingOnMeReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e, _ := twoSlotBidWith(t, f)
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		require.NoError(t, err)
		e.granted = map[uuid.UUID]bool{e.tender: true}
		board := e.approver([]string{"board"}, identity.LevelNone)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			if _, _, err := e.svc.WaitingOnMe(e.ctx, board, nil, 10); err != nil {
				return err
			}
			_, err := e.svc.CountWaitingOnMe(e.ctx, board)
			return err
		}}
	}, nil, map[string]errcode.Code{"grants.BatchCheck": errcode.TenderAclUnavailable})
}
