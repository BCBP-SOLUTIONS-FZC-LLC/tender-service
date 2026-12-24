//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
	return twoSlotBidAbout(t, f, nil)
}

// twoSlotBidAbout names one clean document among the inputs when doc is set.
func twoSlotBidAbout(t *testing.T, f *faults, doc *uuid.UUID) (*decisionEnv, svcseal.Decision) {
	t.Helper()
	e := newDecisionEnvWith(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`, f)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
		`[{"decision_kind":"bid","min_risk_score":0,"approver_role":"board"}]`)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	in := svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"}
	if doc != nil {
		*doc = insertDocumentVersion(t, e.id.TenantID, e.tender)
		in.InputRefs = []svcseal.InputRef{{Kind: "document_version", ID: *doc}}
	}
	d, _, err := e.take("bid", in)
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

// §7.2.22 step 18: a decision's inputs are checked again at the last approval.
func TestTheLastApprovalTakesOnlyCleanInputs(t *testing.T) {
	lastApproval := func(t *testing.T) (*decisionEnv, uuid.UUID, svcseal.Decision) {
		var doc uuid.UUID
		e, d := twoSlotBidAbout(t, nil, &doc)
		got, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)
		require.NoError(t, err)
		return e, doc, got
	}
	refused := func(t *testing.T, e *decisionEnv, d svcseal.Decision, code string) {
		_, err := e.approve(e.approver([]string{"board"}, identity.LevelNone), "a2", d, nil)

		assert.Equal(t, code, codeName(t, err))
		got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
		require.NoError(t, err)
		assert.Equal(t, sealing.DecisionAwaiting, got.State)
		assert.Equal(t, "assessing", tenderState(t, e.tender))
	}
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e, doc, d := lastApproval(t)
			setScan(t, doc, state)

			refused(t, e, d, code)
			assert.Zero(t, e.keys.signs, "nothing is sealed")
		})
	}
	t.Run("blocked after the first check", func(t *testing.T) {
		e, doc, d := lastApproval(t)
		e.hook.before = func() { setScan(t, doc, "infected") }

		refused(t, e, d, "DOCUMENT_BLOCKED")
		assert.Nil(t, e.hook.before)
	})
}

func TestTheLastApprovalSealsTheDecision(t *testing.T) {
	e, d := twoSlotBid(t)
	eng := e.approver(nil, identity.LevelApprover)
	board := e.approver([]string{"board"}, identity.LevelNone)

	got, err := e.approve(eng, "a1", d, nil)
	require.NoError(t, err)
	assert.Len(t, sealingDecisionEvents(t, e.tender), 1, "only the taking has been announced")
	assert.Equal(t, sealing.DecisionAwaiting, got.State, "an approval that leaves a slot open seals nothing (§7.4.6 step 13)")
	assert.Equal(t, eng.UserID, *got.Slots[0].ApprovedBy, "the higher level fills the reviewer slot")
	assert.Equal(t, 0, e.keys.signs)
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	got, err = e.approve(board, "a2", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State, "the last slot seals (§7.4.6 step 12)")
	require.NotNil(t, got.CanonicalHash)
	assert.Equal(t, 1, e.keys.signs)
	version, profile := sealColumns(t, "decision_record", d.ID)
	assert.Equal(t, 1, version, "the approval that seals stores the seal's format version")
	assert.Equal(t, "platform", profile, "and its timestamp authority profile")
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
	events := sealingDecisionEvents(t, e.tender)
	require.Len(t, events, 2)
	sealed := events[1]
	assert.Equal(t, "sealed", sealed["state"])
	assert.NotEmpty(t, sealed["sealed_at"])
	assert.Equal(t, *got.CanonicalHash, sealed["canonical_hash"])
	assert.ElementsMatch(t, []any{eng.UserID.String(), board.UserID.String()}, sealed["approver_user_ids"])
	assert.Len(t, sealed["approval_slots"], 2)

	again, err := e.approve(board, "a2", d, nil)
	require.NoError(t, err, "a repeated key replays")
	assert.Equal(t, sealing.DecisionSealed, again.State)
	_, err = e.approve(board, "a3", d, nil)
	assert.Equal(t, "DECISION_NOT_AWAITING_APPROVAL", codeName(t, err))
}

func TestTheLastApprovalOfAVendorSelection(t *testing.T) {
	cases := []struct {
		name  string
		move  string
		want  string
		state string
	}{
		{"selects the offer", "", "", "selected"},
		{"refuses a Package abandoned while it waited", `UPDATE package SET state = 'abandoned', abandon_reason = 'by_user' WHERE id = $1`,
			"PACKAGE_STATE_INVALID", "abandoned"},
		{"refuses an invitation withdrawn while it waited",
			`UPDATE invitation SET status = 'withdrawn', withdrawn_reason = 'vendor_withdrew' WHERE package_id = $1`,
			"SELECTED_OFFER_MISSING", "under_evaluation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, `{"vendor_selection":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
			p := vselWire(t, e)
			d, _, err := e.take("vs", p.input())
			require.NoError(t, err)
			require.Equal(t, sealing.DecisionAwaiting, d.State)
			if tc.move != "" {
				_, err = admin(t).Exec(context.Background(), tc.move, p.pkg)
				require.NoError(t, err)
			}

			got, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)

			assert.Equal(t, tc.state, mvsText(t, `SELECT state::text FROM package WHERE id = $1`, p.pkg))
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, sealing.DecisionSealed, got.State)
				assert.Equal(t, "selected", mvsText(t, `SELECT state::text FROM stage WHERE id = $1`, p.stage))
				return
			}
			assert.Equal(t, tc.want, codeName(t, err), "the author cancels the decision and takes a new one")
			assert.Equal(t, "awaiting_approval", mvsText(t, `SELECT state::text FROM decision_record WHERE id = $1`, d.ID), "nothing is sealed")
			assert.Equal(t, 0, mvsCount(t, `SELECT count(*) FROM invitation WHERE id = $1 AND selected_at IS NOT NULL`, p.inv))
			_, err = e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)
			assert.Equal(t, tc.want, codeName(t, err), "the refusal released the key, so a retry runs again")
		})
	}
}

func TestApprovalEventsNameTheirRecipients(t *testing.T) {
	t.Run("on an ordinary Tender taking names the open slots' departments and the seal names no department", func(t *testing.T) {
		e, d := twoSlotBid(t)
		_, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)
		require.NoError(t, err)
		_, err = e.approve(e.approver([]string{"board"}, identity.LevelNone), "a2", d, nil)
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"department:" + engDept.String()}, {}}, decisionRecipients(t, e.tender))
	})
	t.Run("on a restricted Tender taking names the grant holders but not the taker and the seal names no one", func(t *testing.T) {
		e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
		approver, holder := e.approver(nil, identity.LevelApprover), uuid.New()
		e.acl.grants = map[uuid.UUID]lifecycle.AccessGrant{
			holder:          {UserID: holder, Level: access.LevelView},
			e.id.UserID:     {UserID: e.id.UserID, Level: access.LevelApprove},
			approver.UserID: {UserID: approver.UserID, Level: access.LevelApprove},
		}
		e.granted[e.tender] = true
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		require.NoError(t, err)
		d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		_, err = e.approve(approver, "a1", d, nil)
		require.NoError(t, err)

		got := decisionRecipients(t, e.tender)
		require.Len(t, got, 2)
		assert.ElementsMatch(t, []string{"user:" + holder.String(), "user:" + approver.UserID.String()}, got[0], "taking: all but the taker")
		assert.Empty(t, got[1], "sealing: no one")
	})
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

func TestPriceSealedByItsLastApprovalKeepsTheRiskProfileVersion(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "active")
	deliverable := decisionDeliverable(t, e)
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "compiled_offer", StageType: "bid_preparation"}
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
		`[{"decision_kind":"price","min_risk_score":0,"approver_role":"board"}]`)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	d, _, err := e.take("price", svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &deliverable,
		PriceTerms: &svcseal.PriceTerms{Margin: "10", Contingency: "5", FinalPrice: "1250.50", Currency: "AED"}})
	require.NoError(t, err)
	require.Len(t, d.Slots, 1)

	got, err := e.approve(e.approver([]string{"board"}, identity.LevelNone), "a1", d, nil)

	require.NoError(t, err)
	require.Equal(t, sealing.DecisionSealed, got.State)
	requireSealRebuilds(t, e, got, &sealing.RiskRef{Version: 1})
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
	conflict, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, d.RecordVersion, conflict.Extensions["current_record_version"], "§10.3")
	assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "r5"), "a refusal before the claim leaves no key row")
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

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing', held_from_state = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)
	sealed, err := e.approve(board, "r5", d, nil)
	require.NoError(t, err, "the refused key runs again once the version is right")
	assert.Equal(t, sealing.DecisionSealed, sealed.State)
}

func TestLastApproval_TenderStateTheDecisionNoLongerFits(t *testing.T) {
	cases := []struct {
		name string
		kind sealing.DecisionKind
		move string
		want string
	}{
		{"a withdrawal is sealed on a held Tender", sealing.KindWithdraw,
			`UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = $1`, ""},
		{"a bid is refused once the Tender left assessing", sealing.KindBid,
			`UPDATE tender SET state = 'active' WHERE id = $1`, "DECISION_NOT_ALLOWED_IN_STATE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slot := `[{"department_id":"` + engDept.String() + `","role_level":"reviewer"}]`
			e := newDecisionEnv(t, `{"bid":`+slot+`,"withdraw":`+slot+`}`)
			d, _, err := e.take("d", svcseal.TakeInput{Kind: tc.kind, Outcome: string(tc.kind)})
			require.NoError(t, err)
			require.Equal(t, sealing.DecisionAwaiting, d.State)
			_, err = admin(t).Exec(context.Background(), tc.move, e.tender)
			require.NoError(t, err)

			got, err := e.approve(e.approver(nil, identity.LevelApprover), "a", d, nil)

			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, sealing.DecisionSealed, got.State)
				return
			}
			assert.Equal(t, tc.want, codeName(t, err))
			state, _ := sealingDecisionColumns(t, d.ID)
			assert.Equal(t, string(sealing.DecisionAwaiting), state)
		})
	}
}

func TestApprovalWarnings(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"reviewer"},{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	e.id.Departments = map[uuid.UUID]identity.Level{engDept: identity.LevelApprover}
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	e.singleSeniorApprover(t, true)

	got, err := e.approve(e.id, "w1", d, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{sealing.WarnApproverIsDecider}, got.Slots[0].Warnings, "§7.4.6 step 7")
	lowest := slices.MinFunc(d.Slots, func(a, b sealing.Slot) int { return strings.Compare(a.ID.String(), b.ID.String()) })
	for _, sl := range got.Slots {
		assert.Equal(t, sl.ID != lowest.ID, sl.Open(), "with no slot named, the matching slot with the lowest id is filled")
	}
	got, err = e.approve(e.id, "w2", d, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{sealing.WarnSamePersonMultipleSlots, sealing.WarnApproverIsDecider}, got.Slots[1].Warnings)
	got, err = e.approve(e.id, "w3", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State, "the decider may fill every slot")
}

// singleSeniorApprover sets the tenant's setting that lets one person fill several approval slots.
func (e *decisionEnv) singleSeniorApprover(t *testing.T, on bool) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, single_senior_approver) VALUES ($1, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET single_senior_approver = EXCLUDED.single_senior_approver`, e.id.TenantID, on)
	require.NoError(t, err)
}

func filledWarnings(t *testing.T, tender uuid.UUID) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT coalesce(payload->>'warnings', '') FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'DecisionApprovalFilled' ORDER BY seq`, tender)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var w string
		require.NoError(t, rows.Scan(&w))
		out = append(out, w)
	}
	return out
}

func TestApprovalByAPersonWhoFilledAnotherSlotNeedsTheSetting(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	first := e.approver(nil, identity.LevelReviewer)
	_, err = e.approve(first, "s1", d, nil)
	require.NoError(t, err)

	_, err = e.approve(first, "s2", d, nil)
	assert.Equal(t, "APPROVER_ALREADY_ACTED", codeName(t, err), "the setting is off by default (§7.4.6 step 7)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
	assert.True(t, got.Slots[1].Open(), "the slot stays open")
	assert.Len(t, filledWarnings(t, e.tender), 1, "the refusal appends no approval entry")

	e.singleSeniorApprover(t, true)
	got, err = e.approve(first, "s2", d, nil)
	require.NoError(t, err, "the same key runs again once the setting is on")
	assert.Equal(t, sealing.DecisionSealed, got.State)
	assert.Equal(t, []string{sealing.WarnSamePersonMultipleSlots}, got.Slots[1].Warnings, "the response carries the warning")
	assert.Equal(t, []string{"", `["same_person_multiple_slots"]`}, filledWarnings(t, e.tender), "the DecisionApprovalFilled entry carries it")
	requireSealRebuilds(t, e, got, nil)
	approvals, ok := svcseal.CanonicalRecord(got.Decision, nil)["approvals"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, approvals, 2)
	assert.Equal(t, []string{sealing.WarnSamePersonMultipleSlots}, approvals[1]["warnings"], "the sealed record carries it")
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

func TestTheLastBidApprovalNeedsTheEstimateStill(t *testing.T) {
	e, d := twoSlotBid(t)
	_, err := e.approve(e.approver(nil, identity.LevelApprover), "e1", d, nil)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = NULL, estimated_value_currency = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)

	_, err = e.approve(e.approver([]string{"board"}, identity.LevelNone), "e2", d, nil)
	assert.Equal(t, "ESTIMATE_REQUIRED", codeName(t, err), "the last approval re-reads the estimate (§7.4.6 step 8)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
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

	items, _, err = e.svc.WaitingOnMe(e.ctx, e.approver(nil, identity.LevelPreparator), nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items, "a lower level matches no slot")
	nobody := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
	n, err = e.svc.CountWaitingOnMe(e.ctx, nobody)
	require.NoError(t, err)
	assert.Zero(t, n, "a caller with no role and no department waits for nothing, though slots are open")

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
	n, err = e.svc.CountWaitingOnMe(e.ctx, board)
	require.NoError(t, err)
	assert.Zero(t, n, "a grant does not bring a restricted Tender into the count")
	e.grantAt = access.LevelEdit
	items, _, err = e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items, "a grant below approve does not list the slot")
	e.grantAt = access.LevelNone

	_, err = e.approve(board, "x", d, nil)
	require.NoError(t, err)
	items, _, err = e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items, "a filled slot never appears (§7.4.8 step 5)")
}

func TestWaitingOnMe_RestrictedRowWithoutAnApproveGrant_LeavesTheOtherRows(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	cases := []struct {
		name    string
		granted bool
		level   access.Level
		until   *time.Time
	}{
		{"no grant", false, access.LevelNone, nil},
		{"a grant below approve", true, access.LevelEdit, nil},
		{"an expired approve grant", true, access.LevelApprove, &expired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
			_, _, err := e.take("restricted", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			require.NoError(t, err)
			other := uuid.New()
			require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
			setTenderState(t, other, "assessing")
			withEstimate(t, other)
			open, _, err := e.svc.Take(e.ctx, e.id, &write.Key{Value: "other", Fingerprint: "other"}, other,
				svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", Rationale: "Strong fit."})
			require.NoError(t, err)
			asReplica(t, "UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = '"+e.tender.String()+"'")
			e.granted, e.grantAt, e.grantUntil = map[uuid.UUID]bool{e.tender: tc.granted}, tc.level, tc.until

			items, _, err := e.svc.WaitingOnMe(e.ctx, e.approver(nil, identity.LevelApprover), nil, 10)

			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, open.ID, items[0].DecisionID)
		})
	}
}

func TestLastApproval_StageTriggerCheckFails_StillAnswers200(t *testing.T) {
	e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(gomock.NewController(t))
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(profile.Profile{}, errInjected)
	logger := &recordLog{}
	pool := tenantPool(t, postgres.RoleApp)
	e.svc.WithStageTriggers(svclc.NewStageTriggers(postgres.NewTransactor(pool), pglc.NewStore(pool), profiles, postgres.NewOutbox(), logger))

	got := e.api.keyed(e.approver(nil, identity.LevelApprover), http.MethodPost, e.path(d.ID.String(), "approvals"),
		map[string]any{"record_version": d.RecordVersion}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "sealed", got["state"])
	assert.Equal(t, 1, logger.count(), "the failed check is logged")
	assert.Empty(t, triggerNotices(t, e.tender))
	assert.Equal(t, "active", tenderState(t, e.tender))
}

func TestApprovalOnARestrictedTender_GrantLookupDown_Answers503(t *testing.T) {
	e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	asReplica(t, "UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = '"+e.tender.String()+"'")
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	down := sealingChecksDownGrants{errcode.New(errcode.TenderACLUnavailable, "")}
	e.hook.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sealingDepts{}, down, store), store, nil, nil, nil, nil))

	e.api.keyed(e.approver(nil, identity.LevelApprover), http.MethodPost, e.path(d.ID.String(), "approvals"),
		map[string]any{"record_version": d.RecordVersion}).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")

	var filled, keys int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE approved_at IS NOT NULL) FROM decision_approval WHERE decision_id = $1`, d.ID).Scan(&filled))
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key <> 'bid'`, e.id.TenantID).Scan(&keys))
	assert.Zero(t, filled)
	assert.Zero(t, keys, "nothing is claimed")
}

func TestWaitingOnMe_CancelledDecision_LeavesNoSlot(t *testing.T) {
	e, d := twoSlotBid(t)
	board := e.approver([]string{"board"}, identity.LevelNone)
	_, _, err := e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c", Fingerprint: "c"}, e.tender, d.ID, d.RecordVersion)
	require.NoError(t, err)

	items, _, err := e.svc.WaitingOnMe(e.ctx, board, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, items)
	n, err := e.svc.CountWaitingOnMe(e.ctx, board)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestCountWaitingOnMe_DepartmentSlot_CountsFromTheSlotLevelUp(t *testing.T) {
	cases := []struct {
		name  string
		level identity.Level
		want  int
	}{
		{name: "a lower level is not counted", level: identity.LevelPreparator, want: 0},
		{name: "the slot's own level is counted", level: identity.LevelReviewer, want: 1},
		{name: "a higher level is counted", level: identity.LevelApprover, want: 1},
		{name: "no level is not counted", level: identity.LevelNone, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
			d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			require.NoError(t, err)
			require.Len(t, d.Slots, 1)

			n, err := e.svc.CountWaitingOnMe(e.ctx, e.approver(nil, tc.level))
			require.NoError(t, err)
			assert.Equal(t, tc.want, n, "§7.4.6 step 6: the caller's level is compared with the slot's")
		})
	}
}

func TestCountWaitingOnMe_TenderAclDown_CountsWithoutAnAclCall(t *testing.T) {
	f := newFaults()
	f.target = "grants.BatchCheck#1"
	e, _ := twoSlotBidWith(t, f)
	board := e.approver([]string{"board"}, identity.LevelNone)
	f.armed = true

	n, err := e.svc.CountWaitingOnMe(e.ctx, board)
	require.NoError(t, err, "the count asks no peer, so a down ACL cannot fail it (§7.4.8 step 7)")
	assert.Equal(t, 1, n)
	ids := make([]string, len(f.calls))
	for i, c := range f.calls {
		ids[i] = c.id
	}
	assert.Equal(t, []string{"seal.CountWaitingOnMe#1"}, ids, "the store is the only call; no grants call")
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

func TestWaitingOnMe_OpenSlotsOfAnotherTenant_AreNotListed(t *testing.T) {
	mine, mineDecision := twoSlotBid(t)
	other, otherDecision := twoSlotBid(t)
	require.NotEqual(t, mine.id.TenantID, other.id.TenantID)

	cases := []struct {
		name     string
		env      *decisionEnv
		decision svcseal.Decision
	}{
		{name: "the first tenant", env: mine, decision: mineDecision},
		{name: "the second tenant", env: other, decision: otherDecision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caller := tc.env.approver([]string{"board"}, identity.LevelApprover)
			items, next, err := tc.env.svc.WaitingOnMe(tc.env.ctx, caller, nil, 10)
			require.NoError(t, err)
			require.Len(t, items, 2, "the board slot and the engineering reviewer slot of its own tenant only")
			for _, it := range items {
				assert.Equal(t, tc.decision.ID, it.DecisionID, "a slot of the other tenant's decision never shows, though it matches the same role and department")
			}
			assert.Nil(t, next)
			n, err := tc.env.svc.CountWaitingOnMe(tc.env.ctx, caller)
			require.NoError(t, err)
			assert.Equal(t, 2, n)
		})
	}
}

func TestWaitingOnMe_FullPageLosingRowsToTheGrantCheck_StillNamesTheNextPage(t *testing.T) {
	entry := `{"department_id":"` + engDept.String() + `","role_level":"approver"}`
	e := newDecisionEnv(t, `{"withdraw":[`+entry+`,`+entry+`,`+entry+`]}`)
	d, _, err := e.take("w", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)
	require.Len(t, d.Slots, 3)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	eng := e.approver(nil, identity.LevelApprover)

	items, next, err := e.svc.WaitingOnMe(e.ctx, eng, nil, 2)
	require.NoError(t, err)
	assert.Empty(t, items, "the grant check drops every row of the restricted Tender")
	require.NotNil(t, next, "the cursor is the last row read, so the page still advances (§7.4.8 step 6)")

	items, next, err = e.svc.WaitingOnMe(e.ctx, eng, next, 2)
	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Nil(t, next, "the row left after the cursor ends the walk")

	e.granted = map[uuid.UUID]bool{e.tender: true}
	items, next, err = e.svc.WaitingOnMe(e.ctx, eng, nil, 2)
	require.NoError(t, err)
	assert.Len(t, items, 2, "with the grant the same page keeps both rows")
	assert.NotNil(t, next)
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

// filledApprovals counts the approvals recorded on the decisions of a Tender.
func filledApprovals(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM decision_approval a
		JOIN decision_record d ON d.id = a.decision_id WHERE d.tender_id = $1 AND a.approved_at IS NOT NULL`, tender).Scan(&n))
	return n
}

func TestApprovingReturnsEveryStoreAndPeerFailure(t *testing.T) {
	t.Run("a slot that leaves others open", func(t *testing.T) {
		var recorded uuid.UUID
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e, d := twoSlotBidWith(t, f)
			if f.target == "" {
				recorded = e.tender
			}
			eng := e.approver(nil, identity.LevelApprover)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.approve(eng, "a1", d, nil)
				return err
			}}
		}, nil, nil)
		assert.Equal(t, 1, filledApprovals(t, recorded), "the run without a failure filled the one slot")
	})
	t.Run("the last slot", func(t *testing.T) {
		var recorded uuid.UUID
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e, d := twoSlotBidWith(t, f)
			if f.target == "" {
				recorded = e.tender
			}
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
			"steps.Task": completeStepAbsorbs, "steps.CompleteTaskAs": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
			"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage": completeStepAbsorbs, "engine.OpenSteps": completeStepAbsorbs,
			"TenderStore.Stage": completeStepAbsorbs,
		}, nil)
		assert.Equal(t, 2, filledApprovals(t, recorded), "the run without a failure filled both slots")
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
		"steps.Task": completeStepAbsorbs, "steps.CompleteTaskAs": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
		"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage": completeStepAbsorbs, "engine.OpenSteps": completeStepAbsorbs,
		"TenderStore.Stage": completeStepAbsorbs,
	}, nil)
}

func TestApprovingAValidityExtensionAfterAnotherRequestArrivedIsRefused(t *testing.T) {
	e := newDecisionEnvWith(t, `{"validity_extension":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`, nil)
	setTenderState(t, e.tender, "submitted")
	request := func(validUntil string, age string) uuid.UUID {
		id := uuid.New()
		_, err := admin(t).Exec(context.Background(), `
			INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
			VALUES ($1, $2, $3, 'validity_extension_request', now() - $4::interval, $5, $6::date)`, id, e.id.TenantID, e.tender, age, uuid.New(), validUntil)
		require.NoError(t, err)
		return id
	}
	first := request("2027-05-20", "1 hour")
	d, _, err := e.take("v", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &first})
	require.NoError(t, err)
	request("2027-09-30", "0 seconds")

	_, err = e.approve(e.approver(nil, identity.LevelApprover), "a", d, nil)

	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "the date taken is that of the request the decision names (§7.4.6 step 8)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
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
			items, _, err := e.svc.WaitingOnMe(e.ctx, board, nil, 10)
			if err != nil {
				return err
			}
			count, err := e.svc.CountWaitingOnMe(e.ctx, board)
			if err == nil {
				assert.Len(t, items, 1, "the one open board slot of the granted Tender")
				assert.Zero(t, count, "the count leaves out a restricted Tender")
			}
			return err
		}}
	}, nil, map[string]errcode.Code{"grants.BatchCheck": errcode.TenderACLUnavailable})
}

// sealingFilledSlots counts the slots of the decision that someone has filled.
func sealingFilledSlots(t *testing.T, e *decisionEnv, d svcseal.Decision) int {
	t.Helper()
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	n := 0
	for _, sl := range got.Slots {
		if !sl.Open() {
			n++
		}
	}
	return n
}

// sealingCalled reports whether the faults wrapper saw a call of the named port method.
func sealingCalled(f *faults, method string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c.id, method+"#") {
			return true
		}
	}
	return false
}

// sealingLoadSwap serves the Tender loads from the at-th on through another access, as when a grant is removed between
// the two loads of one request.
type sealingLoadSwap struct {
	portlc.TenderAccess
	to        portlc.TenderAccess
	at, loads int
}

func (s *sealingLoadSwap) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	s.loads++
	if s.loads >= s.at {
		return s.to.Load(ctx, id, tenderID, need, strong)
	}
	return s.TenderAccess.Load(ctx, id, tenderID, need, strong)
}

func TestApproval_SlotNamedThatIsNotOfTheDecision_RefusesNotAnApprover(t *testing.T) {
	cases := []struct {
		name string
		slot func(d svcseal.Decision) uuid.UUID
	}{
		{"a slot id no decision holds", func(svcseal.Decision) uuid.UUID { return uuid.New() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := twoSlotBid(t)
			slot := tc.slot(d)
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "s1", d, &slot)
			assert.Equal(t, "NOT_AN_APPROVER", codeName(t, err), "a named slot of no slot of this decision matches no one (§7.4.6 step 5)")
			assert.Zero(t, sealingFilledSlots(t, e, d), "nothing was filled")
		})
	}
}

func TestApproval_EveryMatchingSlotFilled_RefusesNotAnApprover(t *testing.T) {
	cases := []struct{ name string }{{"a second engineering approver after the engineering slot is filled"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := twoSlotBid(t)
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "f1", d, nil)
			require.NoError(t, err)
			_, err = e.approve(e.approver(nil, identity.LevelApprover), "f2", d, nil)
			assert.Equal(t, "NOT_AN_APPROVER", codeName(t, err), "the board slot is open but this caller does not match it (§7.4.6 step 5)")
			assert.Equal(t, 1, sealingFilledSlots(t, e, d))
		})
	}
}

func TestApproval_LastSlotOnAClosedTender_RefusesAsClosed(t *testing.T) {
	e, d := twoSlotBid(t)
	_, err := e.approve(e.approver(nil, identity.LevelApprover), "c1", d, nil)
	require.NoError(t, err)
	sealingForceState(t, e.tender, "withdrawn")

	_, err = e.approve(e.approver([]string{"board"}, identity.LevelNone), "c2", d, nil)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "the approval that seals checks the Tender's state (§7.4.6 step 9)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
	assert.Equal(t, 1, sealingFilledSlots(t, e, d), "the last slot stays open")
}

func TestApproval_WithdrawLastSlotOnAClosedTender_RefusesAsClosed(t *testing.T) {
	e := newDecisionEnv(t, `{"withdraw":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	d, _, err := e.take("w", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, d.State)
	sealingForceState(t, e.tender, "withdrawn")

	_, err = e.approve(e.approver(nil, identity.LevelApprover), "w1", d, nil)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender is refused before the on-hold exception for a withdrawal (§7.4.2 step 8)")
	assert.Zero(t, sealingFilledSlots(t, e, d))
}

func TestApproval_NonLastSlotOnAnOnHoldTender_Fills(t *testing.T) {
	e, d := twoSlotBid(t)
	sealingForceState(t, e.tender, "on_hold")

	got, err := e.approve(e.approver(nil, identity.LevelApprover), "h1", d, nil)
	require.NoError(t, err, "no state check runs until the last slot (§7.4.6 step 9)")
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
	assert.Equal(t, 1, sealingFilledSlots(t, e, d))
	assert.Equal(t, "on_hold", tenderState(t, e.tender))
}

func TestApproval_TenderChangesBeforeTheLockOnTheLastSlot_CommitRefuses(t *testing.T) {
	cases := []struct{ name, state, code string }{
		{"the Tender is closed", "withdrawn", "TENDER_CLOSED"},
		{"the Tender is put on hold", "on_hold", "TENDER_ON_HOLD"},
		{"the Tender moves to a state with no bid decision", "active", "DECISION_NOT_ALLOWED_IN_STATE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := twoSlotBid(t)
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "k1", d, nil)
			require.NoError(t, err)
			board := e.approver([]string{"board"}, identity.LevelNone)
			ran := false
			e.hook.before = func() {
				ran = true
				sealingForceState(t, e.tender, tc.state)
			}

			_, err = e.approve(board, "k2", d, nil)
			require.True(t, ran, "the state changed between the pre-check and the lock")
			assert.Equal(t, tc.code, codeName(t, err), "the lock re-checks the state (§7.4.6 step 9)")
			assert.Equal(t, 1, sealingFilledSlots(t, e, d), "the last slot stays open")

			sealingForceState(t, e.tender, "assessing")
			got, replayed, err := e.svc.Approve(e.ctx, board, &write.Key{Value: "k2", Fingerprint: "k2"}, e.tender, d.ID, nil, d.RecordVersion)
			require.NoError(t, err, "the refusal released the key, so a retry runs again")
			assert.False(t, replayed)
			assert.Equal(t, sealing.DecisionSealed, got.State)
		})
	}
}

func TestApproval_DecisionOfAnotherTenderOrTenant_AnswersNotFound(t *testing.T) {
	rules := `{"bid":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`
	t.Run("a decision of another Tender of the tenant", func(t *testing.T) {
		e := newDecisionEnv(t, rules)
		other := uuid.New()
		require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
		setTenderState(t, other, "assessing")
		withEstimate(t, other)
		foreign, _, err := e.svc.Take(e.ctx, e.id, &write.Key{Value: "o1", Fingerprint: "o1"}, other,
			svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", Rationale: "Fit."})
		require.NoError(t, err)
		require.Equal(t, sealing.DecisionAwaiting, foreign.State)

		_, _, err = e.svc.Approve(e.ctx, e.approver(nil, identity.LevelApprover), &write.Key{Value: "m1", Fingerprint: "m1"}, e.tender,
			foreign.ID, nil, foreign.RecordVersion)
		assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err), "the decision is of another Tender (§7.4.6 step 3)")
		still, err := e.svc.Get(e.ctx, e.id, other, foreign.ID)
		require.NoError(t, err)
		assert.True(t, still.Slots[0].Open(), "the other Tender's slot is untouched")
	})
	t.Run("a decision of another tenant", func(t *testing.T) {
		e, rival := newDecisionEnv(t, rules), newDecisionEnv(t, rules)
		foreign, _, err := rival.take("o1", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)

		_, _, err = e.svc.Approve(e.ctx, e.approver(nil, identity.LevelApprover), &write.Key{Value: "m2", Fingerprint: "m2"}, e.tender,
			foreign.ID, nil, foreign.RecordVersion)
		assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err), "row-level security hides the other tenant's decision")
		still, err := rival.svc.Get(rival.ctx, rival.id, rival.tender, foreign.ID)
		require.NoError(t, err)
		assert.True(t, still.Slots[0].Open())
	})
}

func TestApproval_ReplayWithoutViewAccess_AnswersTenderNotFound(t *testing.T) {
	e, d := twoSlotBid(t)
	eng := e.approver(nil, identity.LevelApprover)
	got, err := e.approve(eng, "v1", d, nil)
	require.NoError(t, err)
	require.Equal(t, 1, sealingFilledSlots(t, e, got))

	asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
	sealingGrantLevel(t, e, access.LevelNone)
	back, replayed, err := e.svc.Approve(e.ctx, eng, &write.Key{Value: "v1", Fingerprint: "v1"}, e.tender, d.ID, nil, d.RecordVersion)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "a replay reads the decision back through the view check (§10.3 rule 8)")
	assert.True(t, replayed)
	assert.Equal(t, uuid.Nil, back.ID, "no decision is returned")
}

func TestApproval_ResponseRationale_DecryptsOrAnswersNullWhenRedacted(t *testing.T) {
	cases := []struct {
		name    string
		redact  bool
		want    *string
		decrypt bool
	}{
		{"a stored rationale is decrypted", false, new("Strong fit with our pipeline."), true},
		{"a redacted rationale answers null and decrypts nothing", true, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFaults()
			e, d := twoSlotBidWith(t, f)
			if tc.redact {
				asReplica(t, "UPDATE decision_record SET protected = 'redacted' WHERE id = '"+d.ID.String()+"'")
			}
			f.armed = true

			got, err := e.approve(e.approver(nil, identity.LevelApprover), "p1", d, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Rationale, "§7.4.3 step 2")
			assert.Equal(t, tc.decrypt, sealingCalled(f, "crypto.Decrypt"))
		})
	}
}

func TestApproval_ReplayOrRereadFindsNoDecision_Answers404Or500(t *testing.T) {
	approved := func(t *testing.T, f *faults) (*decisionEnv, svcseal.Decision, identity.Identity) {
		e, d := twoSlotBidWith(t, f)
		eng := e.approver(nil, identity.LevelApprover)
		_, err := e.approve(eng, "n1", d, nil)
		require.NoError(t, err)
		return e, d, eng
	}
	replay := func(e *decisionEnv, d svcseal.Decision, eng identity.Identity) error {
		_, replayed, err := e.svc.Approve(e.ctx, eng, &write.Key{Value: "n1", Fingerprint: "n1"}, e.tender, d.ID, nil, d.RecordVersion)
		if replayed {
			return err
		}
		return errors.New("the key did not replay")
	}
	t.Run("the decision is gone", func(t *testing.T) {
		e, d, eng := approved(t, nil)
		asReplica(t, "DELETE FROM decision_record WHERE id = '"+d.ID.String()+"'")
		assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, replay(e, d, eng)), "§7.4.6 step 3")
	})
	t.Run("the decision is of another Tender", func(t *testing.T) {
		e, d, eng := approved(t, nil)
		asReplica(t, "UPDATE decision_record SET tender_id = '"+uuid.NewString()+"' WHERE id = '"+d.ID.String()+"'")
		assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, replay(e, d, eng)))
	})
	t.Run("the read fails with a plain error", func(t *testing.T) {
		f := newFaults()
		e, d, eng := approved(t, f)
		f.target, f.armed = "seal.Decision#1", true
		err := replay(e, d, eng)
		require.ErrorIs(t, err, errInjected)
		_, coded := errcode.As(err)
		assert.False(t, coded, "a plain store error carries no code of its own, so the route answers 500 INTERNAL_ERROR")
	})
}

func TestApproval_LastSlotGrantRemovedAfterTheFirstLoad_AnswersByTheSecondLoad(t *testing.T) {
	cases := []struct {
		name  string
		level access.Level
		code  string
	}{
		{"the grant is gone", access.LevelNone, "TENDER_NOT_FOUND"},
		{"the grant drops to view", access.LevelView, "GRANT_LEVEL_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := twoSlotBid(t)
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "g1", d, nil)
			require.NoError(t, err)
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			e.granted[e.tender] = true
			current := e.hook.TenderAccess
			sealingGrantLevel(t, e, tc.level)
			e.hook.TenderAccess = &sealingLoadSwap{TenderAccess: current, to: e.hook.TenderAccess, at: 2}

			_, err = e.approve(e.approver([]string{"board"}, identity.LevelNone), "g2", d, nil)
			assert.Equal(t, tc.code, codeName(t, err), "the load that reads the Tender for the seal refuses (§7.4.6 step 1)")
			e.hook.TenderAccess = current
			assert.Equal(t, 1, sealingFilledSlots(t, e, d), "the last slot stays open")
		})
	}
}

func TestApproval_LastSlotOfOtherKinds_ReadsNoEntitlementOrValidityRequest(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		approvals string
		in        func(request uuid.UUID) svcseal.TakeInput
		entitled  bool
		validity  bool
	}{
		{"a no_bid decision", "", `{"no_bid":[{"department_id":"%s","role_level":"approver"}]}`,
			func(uuid.UUID) svcseal.TakeInput {
				return svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid"}
			}, false, false},
		{"a withdrawal", "", `{"withdraw":[{"department_id":"%s","role_level":"approver"}]}`,
			func(uuid.UUID) svcseal.TakeInput {
				return svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"}
			}, false, false},
		{"a refused validity extension", "submitted", `{"validity_extension":[{"department_id":"%s","role_level":"approver"}]}`,
			func(r uuid.UUID) svcseal.TakeInput {
				return svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "refuse", ResponseID: &r}
			}, false, false},
		{"an accepted validity extension reads its request", "submitted", `{"validity_extension":[{"department_id":"%s","role_level":"approver"}]}`,
			func(r uuid.UUID) svcseal.TakeInput {
				return svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &r}
			}, false, true},
		{"a bid reads the entitlements", "", `{"bid":[{"department_id":"%s","role_level":"approver"}]}`,
			func(uuid.UUID) svcseal.TakeInput { return svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"} }, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFaults()
			e := newDecisionEnvWith(t, strings.Replace(tc.approvals, "%s", engDept.String(), 1), f)
			request := uuid.New()
			if tc.state != "" {
				setTenderState(t, e.tender, tc.state)
				_, err := admin(t).Exec(context.Background(), `
					INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
					VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-05-20')`, request, e.id.TenantID, e.tender, uuid.New())
				require.NoError(t, err)
			}
			d, _, err := e.take("t1", tc.in(request))
			require.NoError(t, err)
			require.Equal(t, sealing.DecisionAwaiting, d.State)
			f.armed = true

			got, err := e.approve(e.approver(nil, identity.LevelApprover), "t2", d, nil)
			require.NoError(t, err)
			assert.Equal(t, sealing.DecisionSealed, got.State, "§7.4.6 step 8")
			assert.Equal(t, tc.entitled, sealingCalled(f, "ents.Get"), "the entitlements are read for a bid only")
			assert.Equal(t, tc.validity, sealingCalled(f, "seal.CurrentValidityRequest"), "the validity request is read for an accepted extension only")
		})
	}
}

func revisedOfferApprovals() string {
	return `{"revised_offer":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`
}

func TestRevisedOfferMakeSealedByItsLastApprovalStartsTheRevision(t *testing.T) {
	e := newRevisedEnvWith(t, true, revisedOfferApprovals())
	deadline := time.Now().Add(240 * time.Hour).UTC().Truncate(time.Second)
	d, err := e.make("r1", deadline, e.offer)
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, d.State, "a profile approver gives the revised offer a slot")
	require.Equal(t, "submitted", tenderState(t, e.tender), "nothing moves while the decision awaits approval")

	got, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)

	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State)
	assert.Equal(t, "active", tenderState(t, e.tender), "the seal moves the Tender Submitted to Active (§7.4.5)")
	var submission time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT submission_deadline FROM tender WHERE id = $1`, e.tender).Scan(&submission))
	assert.True(t, deadline.Equal(submission), "the submission deadline moves to the decision's")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderRevisionStarted")
	var stage uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM stage WHERE tender_id = $1 AND stage_type = 'bid_preparation'
		AND started_by_service AND id <> $2`, e.tender, e.oldStage).Scan(&stage))
	var stageOf uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT stage_id FROM deliverable WHERE id = $1`, e.offer).Scan(&stageOf))
	assert.Equal(t, stage, stageOf, "the reopened Deliverable moves into the new round (§7.3.30)")
}

func TestRevisedOfferMakeLastApprovalRefusedWhenItsReferencesChanged(t *testing.T) {
	deadline := time.Now().Add(240 * time.Hour).UTC().Truncate(time.Second)
	cases := []struct {
		name string
		// change alters the world while the decision waits and returns the approver who then acts.
		change func(e *revisedEnv) identity.Identity
	}{
		{"the reopened Deliverable is no longer Approved", func(e *revisedEnv) identity.Identity {
			e.roles.role.State = authoring.DeliverableInPreparation
			return e.approver(nil, identity.LevelApprover)
		}},
		{"the submission deadline has passed", func(e *revisedEnv) identity.Identity {
			later := deadline.Add(time.Hour)
			e.svc.WithClock(func() time.Time { return later })
			id := e.approver(nil, identity.LevelApprover)
			id.AuthTime = later.Format(time.RFC3339)
			return id
		}},
		{"a later revised-offer request replaced the one the decision answers", func(e *revisedEnv) identity.Identity {
			_, err := admin(t).Exec(context.Background(), `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id)
				VALUES ($1, $2, $3, 'revised_offer_request', now() + interval '1 hour', $4)`, uuid.New(), e.id.TenantID, e.tender, uuid.New())
			require.NoError(t, err)
			return e.approver(nil, identity.LevelApprover)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRevisedEnvWith(t, true, revisedOfferApprovals())
			d, err := e.make("r1", deadline, e.offer)
			require.NoError(t, err)
			approver := tc.change(e)

			_, err = e.approve(approver, "a1", d, nil)

			assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "the author cancels and takes a new decision")
			state, _ := sealingDecisionColumns(t, d.ID)
			assert.Equal(t, string(sealing.DecisionAwaiting), state, "the refused approval seals nothing")
			assert.Equal(t, "submitted", tenderState(t, e.tender))
		})
	}
}
