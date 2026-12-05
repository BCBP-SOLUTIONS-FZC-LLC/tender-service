//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func tenderService(t *testing.T) *svclc.Tenders {
	t.Helper()
	return tenderServiceWith(t, nil)
}

// tenderServiceWith builds the Tender service with every port it depends on wrapped by f, when f is set.
func tenderServiceWith(t *testing.T, f *faults) *svclc.Tenders {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	store := wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(pglc.NewStore(pool)))
	access := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), store)
	writes := write.NewRunner(postgres.NewTransactor(pool), wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	return svclc.NewTenders(access, store, wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes,
		wrapped[port.Encrypter](t, f, "Crypto", mocks.NewMockEncrypter, port.Encrypter(crypto)))
}

func insertStage(t *testing.T, tenant, tender uuid.UUID, stageType string, instance bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var inst *uuid.UUID
	if instance {
		v := uuid.New()
		inst = &v
	}
	_, err := admin(t).Exec(context.Background(), `
		INSERT INTO stage (id, tenant_id, tender_id, stage_type, workflow_id, workflow_version_id, started_by_subject_id,
		                   workflow_instance_id, engine_applied)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $8::uuid IS NULL THEN NULL ELSE 'running'::engine_posture END)`,
		id, tenant, tender, stageType, uuid.New(), uuid.New(), uuid.New(), inst)
	require.NoError(t, err)
	return id
}

func TestHoldThenCounterpartyWithdrawal(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)

	d, _, err := svc.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	tid := d.ID
	_, _, err = svc.Accept(ctx, id, &write.Key{Value: "accept", Fingerprint: "a"}, tid, nil)
	require.NoError(t, err)
	running := insertStage(t, id.TenantID, tid, "bid_preparation", true)
	notStarted := insertStage(t, id.TenantID, tid, "expression_of_interest", false)

	held, _, err := svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tid, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateOnHold, held.State)
	assert.Equal(t, lifecycle.StateAssessing, *held.HeldFromState)
	assert.Equal(t, 2, held.EngineCallsPending, "both Stages now want paused")

	replay, replayed, err := svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tid, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key replays the result")
	assert.Equal(t, lifecycle.StateOnHold, replay.State)

	w, _, err := svc.CounterpartyWithdrawal(ctx, id, &write.Key{Value: "withdraw", Fingerprint: "w"}, tid, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateWithdrawn, w.State)
	assert.NotNil(t, w.TerminalAt, "the move trigger stamps a terminal state")

	type stageRow struct {
		state, wanted string
		ended         bool
	}
	read := func(sid uuid.UUID) stageRow {
		var r stageRow
		require.NoError(t, admin(t).QueryRow(context.Background(),
			`SELECT state::text, engine_wanted::text, ended_at IS NOT NULL FROM stage WHERE id = $1`, sid).Scan(&r.state, &r.wanted, &r.ended))
		return r
	}
	assert.Equal(t, stageRow{"cancelled", "cancelled", true}, read(running), "closed-state effects cancel every live Stage (§7.1.13)")
	assert.Equal(t, stageRow{"cancelled", "cancelled", true}, read(notStarted))

	var entries int
	var types []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1`, tid).Scan(&entries))
	assert.Equal(t, 6, entries, "recorded, accepted, held, withdrawn and two StageMoved entries")
	var texts int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_entry_text WHERE chain_key = $1`, tid).Scan(&texts))
	assert.Equal(t, 2, texts, "the hold reason and the withdrawal party and reason")

	rows, err := admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1 ORDER BY ordering_seq`, tid.String())
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		types = append(types, s)
	}
	assert.Equal(t, []string{"TenderReceived", "TenderAccepted", "TenderHeld", "TenderWithdrawn"}, types, "ordered by the Tender")
}

func TestContractExecutionMovesThePostBidStageToContracted(t *testing.T) {
	for _, from := range []string{"in_progress", "awarded"} {
		t.Run(from, func(t *testing.T) {
			svc := tenderService(t)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			ctx := asTenant(id.TenantID)
			d, _, err := svc.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Plant"})
			require.NoError(t, err)
			for _, s := range []string{"assessing", "active", "submitted", "won"} {
				_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, d.ID, s)
				require.NoError(t, err)
			}
			postBid := insertStage(t, id.TenantID, d.ID, "post_bid_award", true)
			_, err = admin(t).Exec(context.Background(), `UPDATE stage SET state = $2::stage_state WHERE id = $1`, postBid, from)
			require.NoError(t, err)
			strategy := insertStage(t, id.TenantID, d.ID, "tender_strategy", true)

			res, _, err := svc.RecordContractExecution(ctx, id, &write.Key{Value: "x", Fingerprint: "x"}, d.ID, svclc.ContractExecution{ExecutedOn: "2026-12-01"})
			require.NoError(t, err)
			assert.Equal(t, lifecycle.StateContracted, res.State)
			assert.Equal(t, "2026-12-01", *res.ContractExecutedOn)

			var postState, strategyState string
			var postEnded bool
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, ended_at IS NOT NULL FROM stage WHERE id = $1`, postBid).Scan(&postState, &postEnded))
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, strategy).Scan(&strategyState))
			assert.Equal(t, "contracted", postState, "the live post-bid Stage moves to Contracted (§7.1.12 step 7)")
			assert.False(t, postEnded, "the post-bid Stage keeps running (§7.1.12 step 5)")
			assert.Equal(t, "cancelled", strategyState)

			var cause string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'cause' FROM evidence_log
				WHERE chain_key = $1 AND entry_type = 'StageMoved' AND payload->>'stage_id' = $2`, d.ID, postBid.String()).Scan(&cause))
			assert.Equal(t, lifecycle.CauseContractExecuted, cause)
		})
	}
}

// movedTender creates a Tender and sets its state through the states, as the moves before it would.
func movedTender(t *testing.T, svc *svclc.Tenders, id identity.Identity, states ...string) uuid.UUID {
	t.Helper()
	d, _, err := svc.Create(asTenant(id.TenantID), id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	for _, s := range states {
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, d.ID, s)
		require.NoError(t, err)
	}
	return d.ID
}

func TestTenderMovesReturnEveryStoreAndPeerFailure(t *testing.T) {
	admin1 := func() identity.Identity {
		return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	}
	cases := []struct {
		name   string
		states []string
		stages func(t *testing.T, id identity.Identity, tender uuid.UUID)
		run    func(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID) error
	}{
		{"hold", []string{"assessing"}, func(t *testing.T, id identity.Identity, tender uuid.UUID) {
			insertStage(t, id.TenantID, tender, "bid_preparation", true)
		}, func(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID) error {
			_, _, err := svc.Hold(asTenant(id.TenantID), id, &write.Key{Value: "m", Fingerprint: "m"}, tender, svclc.Hold{Reason: "client asked"})
			return err
		}},
		{"resume", []string{"assessing", "on_hold"}, nil, func(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID) error {
			_, _, err := svc.Resume(asTenant(id.TenantID), id, &write.Key{Value: "m", Fingerprint: "m"}, tender, "client is back")
			return err
		}},
		{"counterparty withdrawal", []string{"assessing"}, func(t *testing.T, id identity.Identity, tender uuid.UUID) {
			insertStage(t, id.TenantID, tender, "bid_preparation", true)
		}, func(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID) error {
			_, _, err := svc.CounterpartyWithdrawal(asTenant(id.TenantID), id, &write.Key{Value: "m", Fingerprint: "m"}, tender,
				svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
			return err
		}},
		{"confirmed lapse", []string{"assessing"}, func(t *testing.T, id identity.Identity, tender uuid.UUID) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = now() - interval '2 days', lapse_proposed_at = clock_timestamp() WHERE id = $1`, tender)
			require.NoError(t, err)
			insertStage(t, id.TenantID, tender, "expression_of_interest", true)
		}, func(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID) error {
			_, _, err := svc.ConfirmLapse(asTenant(id.TenantID), id, &write.Key{Value: "m", Fingerprint: "m"}, tender, svclc.Lapse{Reason: new("No answer.")})
			return err
		}},
		{"contract execution", []string{"assessing", "active", "submitted", "won"}, func(t *testing.T, id identity.Identity, tender uuid.UUID) {
			insertStage(t, id.TenantID, tender, "post_bid_award", true)
			insertStage(t, id.TenantID, tender, "tender_strategy", true)
		}, func(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID) error {
			_, _, err := svc.RecordContractExecution(asTenant(id.TenantID), id, &write.Key{Value: "m", Fingerprint: "m"}, tender,
				svclc.ContractExecution{ExecutedOn: "2026-12-01", Note: new("Signed.")})
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
				svc, id := tenderServiceWith(t, f), admin1()
				tender := movedTender(t, svc, id, c.states...)
				if c.stages != nil {
					c.stages(t, id, tender)
				}
				return failureScenario{writes: tenderWrites(t, tender), run: func() error { return c.run(svc, id, tender) }}
			}, nil, nil)
		})
	}
}
