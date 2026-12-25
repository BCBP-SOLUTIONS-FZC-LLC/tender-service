//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	domainaccess "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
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

// systemDepartments answers the department read that a Create makes for TenderReceived's recipients.
func systemDepartments(ctrl *gomock.Controller) *mocks.MockSystemDepartments {
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(domainaccess.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	return depts
}

// tenderServiceWith builds the Tender service with every port it depends on wrapped by f, when f is set.
func tenderServiceWith(t *testing.T, f *faults) *svclc.Tenders {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	store := wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(pglc.NewStore(pool)))
	// An explicit grant admits the caller to a restricted Tender, which a Tender Admin's role does not.
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(domainaccess.Grant{Level: domainaccess.LevelApprove}, nil).AnyTimes()
	access := svclc.NewAccess(systemDepartments(ctrl), grants, store)
	writes := write.NewRunner(postgres.NewTransactor(pool), wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	return svclc.NewTenders(access, store, wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes,
		wrapped[port.Encrypter](t, f, "Crypto", mocks.NewMockEncrypter, port.Encrypter(crypto))).WithCitations(pgdoc.NewStore(pool))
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

// §7.2.22 step 18: the executed contract copy is a clean document.
func TestContractExecutionTakesOnlyACleanCopy(t *testing.T) {
	arrange := func(t *testing.T) (identity.Identity, uuid.UUID, uuid.UUID, *afterCheck) {
		id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		tender := movedTender(t, tenderServiceWith(t, nil), id, "assessing", "active", "submitted", "won")
		insertStage(t, id.TenantID, tender, "post_bid_award", true)
		return id, tender, insertDocumentVersion(t, id.TenantID, tender), &afterCheck{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp))}
	}
	execute := func(t *testing.T, c *afterCheck, id identity.Identity, tender, doc uuid.UUID) error {
		_, _, err := tenderServiceWith(t, nil).WithCitations(c).RecordContractExecution(asTenant(id.TenantID), id,
			&write.Key{Value: "x", Fingerprint: "x"}, tender,
			svclc.ContractExecution{ExecutedOn: "2026-12-01", DocumentVersionID: &doc, Note: new("Signed.")})
		return err
	}
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			id, tender, doc, c := arrange(t)
			setScan(t, doc, state)

			assert.Equal(t, code, codeName(t, execute(t, c, id, tender, doc)))
			assert.Equal(t, "won", tenderState(t, tender))
		})
	}
	t.Run("blocked after the first check", func(t *testing.T) {
		id, tender, doc, c := arrange(t)
		c.after = func() { setScan(t, doc, "infected") }

		assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, execute(t, c, id, tender, doc)))
		assert.Nil(t, c.after)
		assert.Equal(t, "won", tenderState(t, tender))
	})
	t.Run("a repeated key replays whatever the copy became", func(t *testing.T) {
		id, tender, doc, c := arrange(t)
		require.NoError(t, execute(t, c, id, tender, doc))
		setScan(t, doc, "infected")

		require.NoError(t, execute(t, c, id, tender, doc))
	})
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

func lifecycleInsertClient(t *testing.T, tenant, tender uuid.UUID) {
	t.Helper()
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(),
		`INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch) VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 0)`, client, tenant)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET client_id = $2 WHERE id = $1`, tender, client)
	require.NoError(t, err)
}

func TestResume_FailureInsideOrAfterTheMove_ReturnsTheErrorAndKeepsWhatCommitted(t *testing.T) {
	cases := []struct {
		name      string
		target    string
		client    bool
		committed bool
	}{
		{name: "evidence append fails", target: "Evidence.Append#1"},
		{name: "outbox enqueue fails", target: "Outbox.Enqueue#1"},
		{name: "stage posture update fails", target: "Store.SetStagesWanted#1"},
		{name: "detail read after commit fails", target: "Store.Get#2", committed: true},
		{name: "client read after commit fails", target: "Store.Client#1", client: true, committed: true},
		{name: "pending call count after commit fails", target: "Store.PendingEngineCalls#1", committed: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFaults()
			f.target = c.target
			svc := tenderServiceWith(t, f)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			tender := movedTender(t, svc, id, "assessing", "on_hold")
			if c.client {
				lifecycleInsertClient(t, id.TenantID, tender)
			}
			writes := tenderWrites(t, tender)
			before := writes()

			f.armed = true
			_, _, err := svc.Resume(asTenant(id.TenantID), id, &write.Key{Value: "resume", Fingerprint: "r"}, tender, "client is back")
			require.ErrorIs(t, err, errInjected)

			var state string
			var held *string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, held_from_state::text FROM tender WHERE id = $1`, tender).Scan(&state, &held))
			if c.committed {
				assert.Equal(t, "assessing", state, "the Tender is resumed although the answer failed")
				assert.Nil(t, held)
				assert.Equal(t, before+2, writes(), "the TenderMoved entry and the TenderResumed event committed")
				return
			}
			assert.Equal(t, "on_hold", state, "the move rolled back with the failed write")
			require.NotNil(t, held)
			assert.Equal(t, "assessing", *held)
			assert.Equal(t, before, writes(), "no entry or event stays from the failed move")
		})
	}
}

// lifecycleStaleLock answers the Tender lock as held while its row is not, as a read of the lock taken before another
// writer moved the row would. The row lock keeps that from happening for real.
type lifecycleStaleLock struct{ portlc.Store }

func (s lifecycleStaleLock) GetForUpdate(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.Store.GetForUpdate(ctx, tenantID, tenderID)
	held := lifecycle.StateAssessing
	t.State, t.HeldFromState = lifecycle.StateOnHold, &held
	return t, err
}

func TestResume_GuardedUpdateFindsTheTenderNoLongerHeld_ReturnsStateChanged(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	store := lifecycleStaleLock{pglc.NewStore(pool)}
	access := svclc.NewAccess(systemDepartments(ctrl), mocks.NewMockGrants(ctrl), store)
	writes := write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
	svc := svclc.NewTenders(access, store, pgevidence.NewLog(), postgres.NewOutbox(), writes, crypto)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tender := movedTender(t, svc, id, "assessing")
	count := tenderWrites(t, tender)
	before := count()

	_, _, err := svc.Resume(asTenant(id.TenantID), id, &write.Key{Value: "resume", Fingerprint: "r"}, tender, "client is back")
	require.ErrorIs(t, err, lifecycle.ErrStateChanged)

	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, tender).Scan(&state))
	assert.Equal(t, "assessing", state, "the guarded update moved nothing")
	assert.Equal(t, before, count())
}

func TestResume_EventAndEntry_CarryOnlyTheOptionalFactsTheTenderHolds(t *testing.T) {
	optional := []string{"sector", "region", "estimated_value", "estimated_value_currency", "bd_owner_user_id", "client_id", "submission_deadline", "terminal_at"}
	cases := []struct {
		name string
		set  bool
		want map[string]bool
	}{
		{name: "no optional fact is set"},
		{name: "some optional facts are set", set: true, want: map[string]bool{"sector": true, "region": true, "bd_owner_user_id": true, "client_id": true, "submission_deadline": true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := tenderService(t)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			tender := movedTender(t, svc, id, "assessing", "on_hold")
			if c.set {
				lifecycleInsertClient(t, id.TenantID, tender)
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET sector = 'energy', region = 'gulf', bd_owner_user_id = $2,
					submission_deadline = '2027-01-31T00:00:00Z' WHERE id = $1`, tender, uuid.New())
				require.NoError(t, err)
			}
			_, _, err := svc.Resume(asTenant(id.TenantID), id, &write.Key{Value: "resume", Fingerprint: "r"}, tender, "client is back")
			require.NoError(t, err)

			var event, entry []string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT ARRAY(SELECT jsonb_object_keys(payload::jsonb -> 'data'))
				FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderResumed'`, tender.String()).Scan(&event))
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT ARRAY(SELECT jsonb_object_keys(payload))
				FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderMoved'`, tender).Scan(&entry))
			for _, k := range optional {
				if c.want[k] {
					assert.Contains(t, event, k)
				} else {
					assert.NotContains(t, event, k)
				}
			}
			assert.ElementsMatch(t, []string{"tender_id", "from_state", "to_state", "cause", "text_sha256"}, entry, "the entry holds no Tender facts")
		})
	}
}

// lifecycleMoveService builds the Tender service over real stores, with the store and the key store wrapped when asked
// and the closed-Tender hooks given. Its pool holds enough connections for two requests that are in a transaction at once.
func lifecycleMoveService(t *testing.T, wrapStore func(portlc.Store) portlc.Store, wrapKeys func(port.IdempotencyStore) port.IdempotencyStore,
	hooks ...svclc.ClosedHook,
) *svclc.Tenders {
	t.Helper()
	pool, err := pgcommon.NewPool(context.Background(), pgcommon.Config{
		DSN: roleDSN(postgres.RoleApp, "tender"), PoolName: "test", MaxConns: 6, GUCProvider: pgcommon.GUCSetFromContext, PGBouncerMode: true,
	})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	var store portlc.Store = pglc.NewStore(pool)
	if wrapStore != nil {
		store = wrapStore(store)
	}
	var keys port.IdempotencyStore = pgidem.NewStore()
	if wrapKeys != nil {
		keys = wrapKeys(keys)
	}
	access := svclc.NewAccess(systemDepartments(ctrl), mocks.NewMockGrants(ctrl), store)
	writes := write.NewRunner(postgres.NewTransactor(pool), keys)
	return svclc.NewTenders(access, store, pgevidence.NewLog(), postgres.NewOutbox(), writes, crypto, hooks...)
}

// lifecycleHeld stops the first request that reaches it after the test armed it, inside its transaction, until it is
// opened: the interleaving of two requests on one Tender is driven, not hoped for (LLD §10.2).
type lifecycleHeld struct {
	entered chan struct{}
	release chan struct{}
	armed   atomic.Bool
	first   sync.Once
	open    sync.Once
}

func newLifecycleHeld(t *testing.T) *lifecycleHeld {
	h := &lifecycleHeld{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(h.opened)
	return h
}

func (h *lifecycleHeld) opened() { h.open.Do(func() { close(h.release) }) }

func (h *lifecycleHeld) hold(ctx context.Context) {
	if !h.armed.Load() {
		return
	}
	held := false
	h.first.Do(func() { held = true })
	if !held {
		return
	}
	close(h.entered)
	select {
	case <-h.release:
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
	}
}

// lifecycleHeldStore holds the first request after it has locked its Tender row.
type lifecycleHeldStore struct {
	portlc.Store
	held *lifecycleHeld
}

func (s lifecycleHeldStore) GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	t, err := s.Store.GetForUpdate(ctx, tenantID, id)
	if err == nil {
		s.held.hold(ctx)
	}
	return t, err
}

// lifecycleHeldKeys holds the first request after it has inserted its key row.
type lifecycleHeldKeys struct {
	port.IdempotencyStore
	held *lifecycleHeld
}

func (k lifecycleHeldKeys) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, lease *time.Time) (*idempotency.Record, error) {
	rec, err := k.IdempotencyStore.Claim(ctx, tenantID, key, fingerprint, lease)
	if err == nil && rec == nil {
		k.held.hold(ctx)
	}
	return rec, err
}

type lifecycleMoveOutcome struct {
	res      svclc.MoveResult
	replayed bool
	err      error
}

func lifecycleStartWithdrawal(svc *svclc.Tenders, id identity.Identity, tender uuid.UUID, key string) <-chan lifecycleMoveOutcome {
	out := make(chan lifecycleMoveOutcome, 1)
	go func() {
		res, replayed, err := svc.CounterpartyWithdrawal(asTenant(id.TenantID), id, &write.Key{Value: key, Fingerprint: "withdraw"}, tender,
			svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
		out <- lifecycleMoveOutcome{res, replayed, err}
	}()
	return out
}

func lifecycleAwaitMove(t *testing.T, out <-chan lifecycleMoveOutcome, who string) lifecycleMoveOutcome {
	t.Helper()
	select {
	case o := <-out:
		return o
	case <-time.After(30 * time.Second):
		t.Fatalf("the %s request did not finish", who)
		return lifecycleMoveOutcome{}
	}
}

func lifecycleAwaitHeld(t *testing.T, held *lifecycleHeld) {
	t.Helper()
	select {
	case <-held.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first request did not reach the held call")
	}
}

// lifecycleAwaitLockWait waits until a statement matching the pattern is blocked on a lock another connection holds.
func lifecycleAwaitLockWait(t *testing.T, pattern, why string) {
	t.Helper()
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND wait_event_type = 'Lock' AND query LIKE $1`, pattern).Scan(&waiting)
		return err == nil && waiting >= 1
	}, 30*time.Second, 5*time.Millisecond, why)
}

// lifecycleWithdrawalWrites counts the TenderMoved entries of the withdrawal and the TenderWithdrawn events of one Tender.
func lifecycleWithdrawalWrites(t *testing.T, tender uuid.UUID) (entries, events int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'TenderMoved' AND payload->>'cause' = 'counterparty_withdrawal'`, tender).Scan(&entries))
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM outbox_events
		WHERE ordering_key = $1::text AND event_type = 'TenderWithdrawn'`, tender).Scan(&events))
	return entries, events
}

func lifecycleTenderAdmin() identity.Identity {
	return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

func TestCounterpartyWithdrawal_TwoKeysAtOnce_OneMovesAndTheOtherIsTenderClosed(t *testing.T) {
	held := newLifecycleHeld(t)
	svc := lifecycleMoveService(t, func(s portlc.Store) portlc.Store { return lifecycleHeldStore{Store: s, held: held} }, nil)
	id := lifecycleTenderAdmin()
	tender := movedTender(t, svc, id, "assessing")
	insertStage(t, id.TenantID, tender, "bid_preparation", true)

	held.armed.Store(true)
	first := lifecycleStartWithdrawal(svc, id, tender, "first")
	lifecycleAwaitHeld(t, held)
	second := lifecycleStartWithdrawal(svc, id, tender, "second")
	lifecycleAwaitLockWait(t, "%FROM tender WHERE%FOR UPDATE%", "the second request waits on the first one's row lock (§10.2)")
	held.opened()

	won, refused := lifecycleAwaitMove(t, first, "first"), lifecycleAwaitMove(t, second, "second")
	require.NoError(t, won.err)
	assert.Equal(t, lifecycle.StateWithdrawn, won.res.State)
	e, ok := errcode.As(refused.err)
	require.True(t, ok, "%v", refused.err)
	assert.Equal(t, errcode.TenderClosed, e.Code, "the second request re-reads the withdrawn state under the lock")
	entries, events := lifecycleWithdrawalWrites(t, tender)
	assert.Equal(t, 1, entries)
	assert.Equal(t, 1, events)
}

func TestCounterpartyWithdrawal_SameKeyAtOnce_BothAnswerOneMove(t *testing.T) {
	held := newLifecycleHeld(t)
	svc := lifecycleMoveService(t, nil, func(k port.IdempotencyStore) port.IdempotencyStore {
		return lifecycleHeldKeys{IdempotencyStore: k, held: held}
	})
	id := lifecycleTenderAdmin()
	tender := movedTender(t, svc, id, "assessing")
	insertStage(t, id.TenantID, tender, "bid_preparation", true)

	held.armed.Store(true)
	first := lifecycleStartWithdrawal(svc, id, tender, "same")
	lifecycleAwaitHeld(t, held)
	second := lifecycleStartWithdrawal(svc, id, tender, "same")
	lifecycleAwaitLockWait(t, "%INSERT INTO idempotency_key%", "the second request waits on the first one's key row (§10.3 rule 4)")
	held.opened()

	won, again := lifecycleAwaitMove(t, first, "first"), lifecycleAwaitMove(t, second, "second")
	require.NoError(t, won.err)
	require.NoError(t, again.err, "the second request is not answered IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.False(t, won.replayed)
	assert.True(t, again.replayed)
	assert.Equal(t, lifecycle.StateWithdrawn, won.res.State)
	assert.Equal(t, won.res.ID, again.res.ID)
	assert.Equal(t, lifecycle.StateWithdrawn, again.res.State)
	entries, events := lifecycleWithdrawalWrites(t, tender)
	assert.Equal(t, 1, entries)
	assert.Equal(t, 1, events)
}

// lifecycleWithdrawalHook records the state it saw and whether it ran in the closing transaction. As a StageDeliverables it
// also stands in for the deliverables module.
type lifecycleWithdrawalHook struct {
	name string
	seen *[]string
	err  error
}

func (h lifecycleWithdrawalHook) OnTenderClosed(ctx context.Context, t lifecycle.Tender) error {
	_, inTx := postgres.TxFrom(ctx)
	*h.seen = append(*h.seen, fmt.Sprintf("%s in_tx=%t state=%s", h.name, inTx, t.State))
	return h.err
}

func (h lifecycleWithdrawalHook) Created(context.Context, portauth.StageStart) error { return nil }
func (h lifecycleWithdrawalHook) Ended(context.Context, portauth.StageEnd) error     { return nil }

func TestCounterpartyWithdrawal_ClosedHooks_RunInOrderInsideTheClosingTransaction(t *testing.T) {
	var seen []string
	svc := lifecycleMoveService(t, nil, nil, lifecycleWithdrawalHook{name: "constructor", seen: &seen}).
		WithDecisions(lifecycleWithdrawalHook{name: "decisions", seen: &seen}).
		WithDeliverables(lifecycleWithdrawalHook{name: "deliverables", seen: &seen}).
		WithClosedHook(lifecycleWithdrawalHook{name: "packages", seen: &seen})
	id := lifecycleTenderAdmin()
	tender := movedTender(t, svc, id, "assessing")
	insertStage(t, id.TenantID, tender, "bid_preparation", true)

	res, _, err := svc.CounterpartyWithdrawal(asTenant(id.TenantID), id, &write.Key{Value: "w", Fingerprint: "w"}, tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateWithdrawn, res.State)
	assert.Equal(t, []string{
		"decisions in_tx=true state=withdrawn",
		"constructor in_tx=true state=withdrawn",
		"deliverables in_tx=true state=withdrawn",
		"packages in_tx=true state=withdrawn",
	}, seen, "sealing decisions first, then the constructor's hooks, then the deliverables module, then any added hook (§7.1.13 step 5)")
}

func TestCounterpartyWithdrawal_ClosedHookFails_RollsBackTheWholeMove(t *testing.T) {
	var seen []string
	svc := lifecycleMoveService(t, nil, nil).WithDecisions(lifecycleWithdrawalHook{name: "decisions", seen: &seen, err: errInjected})
	id := lifecycleTenderAdmin()
	tender := movedTender(t, svc, id, "assessing")
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
	writes := tenderWrites(t, tender)
	before := writes()

	_, _, err := svc.CounterpartyWithdrawal(asTenant(id.TenantID), id, &write.Key{Value: "w", Fingerprint: "w"}, tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.ErrorIs(t, err, errInjected)
	require.Len(t, seen, 1, "the hook ran, after the move and the Stage moves it then undid")

	var state, stageState string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, tender).Scan(&state))
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&stageState))
	assert.Equal(t, "assessing", state)
	assert.NotEqual(t, "cancelled", stageState)
	assert.Equal(t, before, writes(), "no entry and no event were kept")
	var keys int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'w'`, id.TenantID).Scan(&keys))
	assert.Zero(t, keys, "the key row went with the transaction, so a retry can run")
}

func TestCounterpartyWithdrawal_ClosedTender_ReturnsTenderClosedAndKeepsNothing(t *testing.T) {
	cases := []struct {
		name   string
		states []string
	}{
		{name: "lost", states: []string{"assessing", "active", "submitted", "lost"}},
		{name: "lapsed", states: []string{"assessing", "lapsed"}},
		{name: "declined", states: []string{"assessing", "declined"}},
		{name: "withdrawn", states: []string{"assessing", "withdrawn"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := lifecycleMoveService(t, nil, nil)
			id := lifecycleTenderAdmin()
			tender := movedTender(t, svc, id, tc.states...)
			writes := tenderWrites(t, tender)
			before := writes()

			_, _, err := svc.CounterpartyWithdrawal(asTenant(id.TenantID), id, &write.Key{Value: "w", Fingerprint: "w"}, tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.TenderClosed, e.Code)
			assert.Equal(t, before, writes(), "no entry and no event")
			var keys int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'w'`, id.TenantID).Scan(&keys))
			assert.Zero(t, keys, "the refusal rolled the key row back")
		})
	}
}

// lifecycleSetState walks a Tender to a state through moves the table allows.
func lifecycleSetState(t *testing.T, tender string, states ...string) {
	t.Helper()
	for _, s := range states {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
		require.NoError(t, err)
	}
}

func lifecycleDueForLapse(t *testing.T, tender string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET lapse_proposed_at = clock_timestamp(),
		submission_deadline = '2020-01-01T00:00:00Z', offer_valid_until = '2020-02-01T00:00:00Z' WHERE id = $1`, tender)
	require.NoError(t, err)
}

func TestTenderMoveRoutes_AnswerByRoleTenantAndGrant(t *testing.T) {
	e, other := newLCHTTP(t), newLCHTTP(t)
	routes := []struct {
		name  string
		setup func(t *testing.T) string
		path  string
		body  map[string]any
	}{
		{name: "acceptance", path: "acceptance", body: map[string]any{}, setup: func(t *testing.T) string { return e.create(t, "Accept") }},
		{name: "hold", path: "hold", body: map[string]any{"reason": "client asked"}, setup: func(t *testing.T) string { return e.accepted(t, "Hold") }},
		{name: "resume", path: "resume", body: map[string]any{"reason": "client is back"}, setup: func(t *testing.T) string {
			id := e.accepted(t, "Resume")
			lifecycleSetState(t, id, "on_hold")
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET held_from_state = 'assessing' WHERE id = $1`, id)
			require.NoError(t, err)
			return id
		}},
		{name: "lapse", path: "lapse", body: map[string]any{}, setup: func(t *testing.T) string {
			id := e.accepted(t, "Lapse")
			lifecycleDueForLapse(t, id)
			return id
		}},
		{name: "counterparty withdrawal", path: "counterparty-withdrawal", body: map[string]any{"party": "Client", "reason": "budget cut"},
			setup: func(t *testing.T) string { return e.accepted(t, "Withdraw") }},
		{name: "contract execution", path: "contract-execution", body: map[string]any{"executed_on": "2026-12-01"}, setup: func(t *testing.T) string {
			id := e.accepted(t, "Contract")
			lifecycleSetState(t, id, "active", "submitted", "won")
			return id
		}},
	}
	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			id := rt.setup(t)
			path := "/api/v1/tenders/" + id + "/" + rt.path
			state := lifecycleTenderState(t, uuid.MustParse(id))
			send := func(caller identity.Identity) *apiResponse {
				return e.api.keyed(caller, http.MethodPost, path, rt.body)
			}

			send(e.person()).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
			send(e.person(identity.RoleTenantAdmin)).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
			send(other.admin).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
			require.NoError(t, err)
			none, viewer, down, editor := e.person(identity.RoleTenderAdmin), e.person(identity.RoleTenderAdmin),
				e.person(identity.RoleTenderAdmin), e.person(identity.RoleTenderAdmin)
			e.acl.grants[viewer.UserID] = lifecycle.AccessGrant{UserID: viewer.UserID, Level: domainaccess.LevelView}
			e.acl.grants[editor.UserID] = lifecycle.AccessGrant{UserID: editor.UserID, Level: domainaccess.LevelEdit}
			e.acl.unavailable[down.UserID] = true
			send(none).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			send(viewer).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
			send(down).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
			assert.Equal(t, state, lifecycleTenderState(t, uuid.MustParse(id)), "a refused caller moves nothing")

			send(editor).ok(t, http.StatusOK)
			assert.NotEqual(t, state, lifecycleTenderState(t, uuid.MustParse(id)))
		})
	}
}

func TestAcceptRoute_PublishesOnceAndRefusesEveryOtherState(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Bridge works")
	path := "/api/v1/tenders/" + id + "/acceptance"
	key := uuid.NewString()
	send := func(body string) *apiResponse {
		return e.api.do(e.admin, http.MethodPost, path, json.RawMessage(body), "Idempotency-Key", key)
	}

	send(`{}`).ok(t, http.StatusOK)
	send(`{}`).ok(t, http.StatusOK)
	send(`{"note":"other"}`).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	e.api.do(e.admin, http.MethodPost, "/api/v1/tenders/"+e.create(t, "Second")+"/acceptance", json.RawMessage(`{}`), "Idempotency-Key", key).
		refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")

	events := lifecycleEvents(t, id, "TenderAccepted")
	require.Len(t, events, 1)
	assert.Equal(t, "assessing", events[0]["state"])
	assert.Equal(t, false, events[0]["restricted"])
	assert.NotZero(t, events[0]["chain_seq"])
	assert.NotEmpty(t, events[0]["state_changed_at"])
	assert.Equal(t, 1, lifecycleMovedEntries(t, id))

	for _, states := range [][]string{{}, {"on_hold"}, {"withdrawn"}} {
		tender := e.accepted(t, "Held or closed")
		lifecycleSetState(t, tender, states...)
		e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/acceptance", map[string]any{}).
			refused(t, http.StatusConflict, "ACCEPTANCE_NOT_RECEIVED")
		assert.Len(t, lifecycleEvents(t, tender, "TenderAccepted"), 1)
	}
}

func TestHoldAndWithdrawalRoutes_SavedFieldsStagesAndEvents(t *testing.T) {
	e := newLCHTTP(t)
	ctx := context.Background()

	for _, from := range [][]string{{}, {"assessing"}, {"assessing", "active", "submitted"}, {"assessing", "active", "submitted", "won"}} {
		id := e.create(t, "Holdable")
		lifecycleSetState(t, id, from...)
		was := lifecycleTenderState(t, uuid.MustParse(id))
		stage := insertStage(t, e.admin.TenantID, uuid.MustParse(id), "bid_preparation", true)
		reason := strings.Repeat("é", 2000)

		got := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/hold", map[string]any{"reason": reason, "at_counterparty_request": true}).
			ok(t, http.StatusOK).JSON(t)

		assert.Equal(t, was, got["tender"].(map[string]any)["held_from_state"], was)
		var wanted string
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT engine_wanted::text FROM stage WHERE id = $1`, stage).Scan(&wanted))
		assert.Equal(t, "paused", wanted)
		entries := lifecycleEntries(t, id, "TenderMoved")
		require.NotEmpty(t, entries)
		assert.Equal(t, true, entries[len(entries)-1]["at_counterparty_request"])
		assert.NotEmpty(t, entries[len(entries)-1]["text_sha256"])
		events := lifecycleEvents(t, id, "TenderHeld")
		require.Len(t, events, 1)
		assert.Equal(t, was, events[0]["held_from_state"])
		assert.Equal(t, true, events[0]["at_counterparty_request"])
		assert.Equal(t, "on_hold", events[0]["state"])
	}

	id := e.accepted(t, "Held then withdrawn")
	path := "/api/v1/tenders/" + id
	e.api.keyed(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": strings.Repeat("é", 2001)}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Empty(t, lifecycleEvents(t, id, "TenderHeld"))
	e.api.keyed(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "client paused"}).ok(t, http.StatusOK)
	e.api.keyed(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "again"}).refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")
	for _, body := range []string{`{}`, `{"reason":null}`, `{"reason":""}`} {
		r := e.api.keyed(e.admin, http.MethodPost, path+"/resume", json.RawMessage(body))
		r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(r.Body), `"field":"reason"`, body)
	}
	e.api.keyed(e.admin, http.MethodPost, path+"/resume", map[string]any{"reason": strings.Repeat("é", 2001)}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	first := insertStage(t, e.admin.TenantID, uuid.MustParse(id), "bid_preparation", true)
	second := insertStage(t, e.admin.TenantID, uuid.MustParse(id), "tender_strategy", false)
	withdraw := path + "/counterparty-withdrawal"
	for _, body := range []map[string]any{{"party": "  ", "reason": "budget"}, {"party": "Client", "reason": "  "}} {
		e.api.keyed(e.admin, http.MethodPost, withdraw, body).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	key := uuid.NewString()
	send := func(reason string) *apiResponse {
		return e.api.do(e.admin, http.MethodPost, withdraw, map[string]any{"party": "Client", "reason": reason}, "Idempotency-Key", key)
	}
	send("budget cut").ok(t, http.StatusOK)
	send("other").refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	moves := lifecycleStageMoves(t, uuid.MustParse(id))
	assert.Equal(t, map[string]string{first.String() + " cancelled": "tender_closed", second.String() + " cancelled": "tender_closed"}, moves)
	events := lifecycleEvents(t, id, "TenderWithdrawn")
	require.Len(t, events, 1)
	assert.Equal(t, "on_hold", events[0]["withdrawn_from_state"])
	assert.Equal(t, "counterparty", events[0]["party_kind"])
	assert.Equal(t, "withdrawn", events[0]["state"])

	// A key that holds no result yet, as one whose first request still runs does.
	var fingerprint string
	require.NoError(t, admin(t).QueryRow(ctx, `DELETE FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2 RETURNING fingerprint`,
		e.admin.TenantID, key).Scan(&fingerprint))
	_, err := admin(t).Exec(ctx, `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
		VALUES ($1, $2, $3, '2100-01-01T00:00:00Z', '2100-01-01T00:00:00Z')`, e.admin.TenantID, key, fingerprint)
	require.NoError(t, err)
	send("budget cut").refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
}

func TestResumeRoute_PausedStagesAreResumedInTheRequestAndListed(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	path := "/api/v1/tenders/" + id
	e.api.keyed(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "client paused"}).ok(t, http.StatusOK)

	got := e.api.keyed(e.admin, http.MethodPost, path+"/resume", map[string]any{"reason": "client is back"}).ok(t, http.StatusOK).JSON(t)

	assert.EqualValues(t, 0, got["engine_calls_pending"])
	tender := got["tender"].(map[string]any)
	assert.Equal(t, "assessing", tender["state"])
	live := tender["live_stages"].([]any)
	require.Len(t, live, 1)
	row := live[0].(map[string]any)
	assert.Equal(t, stage["id"], row["stage_id"])
	assert.Equal(t, "bid_preparation", row["stage_type"])
	assert.EqualValues(t, 0, row["package_count"])
	assert.Equal(t, false, row["workflow_ended"])
	events := lifecycleEvents(t, id, "TenderResumed")
	require.Len(t, events, 1)
	assert.Equal(t, "assessing", events[0]["resumed_to_state"])
}

func TestLapseRoute_ClosesEveryLiveStageAndPublishesOnce(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Depot")
	tender := uuid.MustParse(id)
	eoi := insertStage(t, e.admin.TenantID, tender, "expression_of_interest", true)
	pq := insertStage(t, e.admin.TenantID, tender, "prequalification", true)
	bid := insertStage(t, e.admin.TenantID, tender, "bid_preparation", true)
	path := "/api/v1/tenders/" + id + "/lapse"

	for _, c := range []struct {
		body   map[string]any
		status int
		code   string
	}{
		{map[string]any{}, http.StatusConflict, "LAPSE_NOT_PROPOSED"},
		{map[string]any{"reason_category": "Bad-Cat"}, http.StatusUnprocessableEntity, "REASON_CATEGORY_INVALID"},
		{map[string]any{"reason": strings.Repeat("é", 2001)}, http.StatusBadRequest, "VALIDATION_FAILED"},
		{map[string]any{"reason": ""}, http.StatusBadRequest, "VALIDATION_FAILED"},
	} {
		e.api.keyed(e.admin, http.MethodPost, path, c.body).refused(t, c.status, c.code)
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET lapse_proposed_at = clock_timestamp() WHERE id = $1`, id)
	require.NoError(t, err)
	e.api.keyed(e.admin, http.MethodPost, path, map[string]any{}).refused(t, http.StatusConflict, "LAPSE_NOT_DUE")
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = '2100-01-01T00:00:00Z' WHERE id = $1`, id)
	require.NoError(t, err)
	e.api.keyed(e.admin, http.MethodPost, path, map[string]any{}).refused(t, http.StatusConflict, "LAPSE_NOT_DUE")
	assert.Empty(t, lifecycleStageMoves(t, tender))
	assert.Empty(t, lifecycleEvents(t, id, "TenderLapsed"))

	lifecycleDueForLapse(t, id)
	key := uuid.NewString()
	body := map[string]any{"reason_category": "deadline_missed", "reason": strings.Repeat("é", 2000)}
	for range 2 {
		got := e.api.do(e.admin, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
		lapsed := got["tender"].(map[string]any)
		assert.Equal(t, "lapsed", lapsed["state"])
		assert.Empty(t, lapsed["live_stages"])
	}
	assert.Equal(t, map[string]string{
		eoi.String() + " lapsed": "lapse_confirmed", pq.String() + " lapsed": "lapse_confirmed", bid.String() + " cancelled": "tender_closed",
	}, lifecycleStageMoves(t, tender))
	events := lifecycleEvents(t, id, "TenderLapsed")
	require.Len(t, events, 1)
	assert.Equal(t, "submission_deadline", events[0]["basis"])
	assert.Equal(t, "2020-01-01T00:00:00Z", events[0]["due_at"])
	e.api.keyed(e.admin, http.MethodPost, path, map[string]any{}).refused(t, http.StatusConflict, "TENDER_CLOSED")

	submitted := e.accepted(t, "Plant")
	lifecycleSetState(t, submitted, "active", "submitted")
	lifecycleDueForLapse(t, submitted)
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+submitted+"/lapse", map[string]any{}).ok(t, http.StatusOK)
	events = lifecycleEvents(t, submitted, "TenderLapsed")
	require.Len(t, events, 1)
	assert.Equal(t, "offer_validity", events[0]["basis"])
	assert.Equal(t, "2020-02-01T00:00:00Z", events[0]["due_at"])
}

type lifecycleFailingOutcome struct{}

func (lifecycleFailingOutcome) OnTenderOutcome(context.Context, identity.Identity, lifecycle.Tender, lifecycle.State, lifecycle.OutcomeFacts) error {
	return errInjected
}

func TestLapse_OutcomeWriteFailsRollsTheLapseBack(t *testing.T) {
	svc := lifecycleMoveService(t, nil, nil).WithOutcomeHook(lifecycleFailingOutcome{})
	id := lifecycleTenderAdmin()
	tender := movedTender(t, svc, id, "assessing")
	lifecycleDueForLapse(t, tender.String())
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)

	_, _, err := svc.ConfirmLapse(asTenant(id.TenantID), id, &write.Key{Value: "l", Fingerprint: "l"}, tender, svclc.Lapse{})

	require.ErrorIs(t, err, errInjected)
	assert.Equal(t, "assessing", lifecycleTenderState(t, tender))
	assert.Equal(t, "in_progress", lifecycleReadStage(t, stage).State)
	assert.Empty(t, lifecycleEvents(t, tender.String(), "TenderLapsed"))
	assert.Empty(t, lifecycleStageMoves(t, tender))
}

func TestLapse_TwoKeysAtOnce_OneLapsesAndTheOtherIsTenderClosed(t *testing.T) {
	held := newLifecycleHeld(t)
	svc := lifecycleMoveService(t, func(s portlc.Store) portlc.Store { return lifecycleHeldStore{Store: s, held: held} }, nil)
	id := lifecycleTenderAdmin()
	tender := movedTender(t, svc, id, "assessing")
	lifecycleDueForLapse(t, tender.String())
	lapse := func(key string) chan error {
		done := make(chan error, 1)
		go func() {
			_, _, err := svc.ConfirmLapse(asTenant(id.TenantID), id, &write.Key{Value: key, Fingerprint: key}, tender, svclc.Lapse{})
			done <- err
		}()
		return done
	}
	await := func(done chan error) error {
		select {
		case err := <-done:
			return err
		case <-time.After(30 * time.Second):
			require.Fail(t, "the lapse never returned")
			return nil
		}
	}

	held.armed.Store(true)
	first := lapse("first")
	lifecycleAwaitHeld(t, held)
	second := lapse("second")
	lifecycleAwaitLockWait(t, "%FROM tender WHERE%FOR UPDATE%", "the second lapse waits on the first one's row lock")
	held.opened()

	require.NoError(t, await(first))
	e, ok := errcode.As(await(second))
	require.True(t, ok)
	assert.Equal(t, errcode.TenderClosed, e.Code)
	assert.Len(t, lifecycleEvents(t, tender.String(), "TenderLapsed"), 1)
}

func TestContractExecutionRoute_DatesStatesAndBodies(t *testing.T) {
	e := newLCHTTP(t)
	won := func() string {
		id := e.accepted(t, "Plant")
		lifecycleSetState(t, id, "active", "submitted", "won")
		return id
	}
	path := func(id string) string { return "/api/v1/tenders/" + id + "/contract-execution" }

	bad := won()
	for _, body := range []string{`{"executed_on":"2026-13-01"}`, `{"executed_on":"2027-02-29"}`, `{"executed_on":"06/12/2026"}`,
		`{"executed_on":"2026-12-01T00:00:00Z"}`, `{"executed_on":""}`, `{"executed_on":"2026-12-01","document_version_id":"x"}`} {
		e.api.keyed(e.admin, http.MethodPost, path(bad), json.RawMessage(body)).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	e.api.keyed(e.admin, http.MethodPost, path(bad), nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, "won", lifecycleTenderState(t, uuid.MustParse(bad)))

	for _, date := range []string{"2028-02-29", "2099-12-31"} {
		id := won()
		e.api.keyed(e.admin, http.MethodPost, path(id), map[string]any{"executed_on": date}).ok(t, http.StatusOK)
		var stored string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT contract_executed_on::text FROM tender WHERE id = $1`, id).Scan(&stored))
		assert.Equal(t, date, stored)
	}

	for _, states := range [][]string{{}, {"assessing"}, {"assessing", "active"}, {"assessing", "active", "submitted"}} {
		id := e.create(t, "Not won")
		lifecycleSetState(t, id, states...)
		e.api.keyed(e.admin, http.MethodPost, path(id), map[string]any{"executed_on": "2026-12-01", "document_version_id": uuid.New()}).
			refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")
	}
}
