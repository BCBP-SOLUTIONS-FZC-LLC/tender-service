//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestRequiredDocumentCheckFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAddendaEnv(t)
	// The versions are recorded with no check of their own, so that the sweeps run the check on a known state.
	e.docs.WithAuthoring(nil)
	e.vers.WithAuthoring(nil)
	prof, err := profile.Parse([]byte(regimeProfile))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	store := pgauth.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET regime = 'public' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	f := newArmedFaults(t)
	svc := svcauth.New(faultyAuthoringDeps(f, svcauth.Deps{
		Tx: tx, Store: store, Reads: store, Tenders: svclc.NewGate(e.tenders), Profiles: fixedProfile{prof}, Crypto: openCrypto{},
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	}))
	check := func(int) error {
		return tx.RunInTx(e.ctx, func(ctx context.Context) error { return svc.CheckRequiredDocuments(ctx, e.id, e.tender) })
	}

	failed := sweepInSubtest(t, "raise", f, e.id.TenantID, check)
	for _, call := range []string{"Tenders.Lock", "Profiles.Latest", "Store.LiveDocumentRoles", "Crypto.Encrypt", "Evidence.Append", "Store.Gaps"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, 1, e.openGaps(t, "drawings"), "a role with no version raises its gap")
	assert.Equal(t, 1, e.openGaps(t, "specification"))

	e.record(t, e.tender, "drawings.pdf", []byte("%PDF-1.7 drawings"))
	failed = sweepInSubtest(t, "close", f, e.id.TenantID, check)
	assert.Contains(t, failed, "Store.CloseGap")
	assert.Equal(t, 0, e.openGaps(t, "drawings"), "a role with a live version closes its gap as re-extracted")
	assert.Equal(t, 1, e.openGaps(t, "specification"), "and the other stays open, raised once")
}

func TestSectionSourceNoticesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	got, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	removed := uuid.New()
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+removed.String()+`'::uuid] WHERE id = '`+got.Version.ID.String()+`'`)
	f := newArmedFaults(t)
	// The step holders only decide who is told: a failed read leaves the department alone.
	f.spare("Reads.StageInstance", "Engine.OpenSteps", "Grants.BatchCheck")
	svc := e.failing(f)

	failed := sweepInSubtest(t, "removed", f, e.id.TenantID, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
			return svc.SourceRemoved(ctx, e.id, e.tender, removed, svcauth.SourceMoved)
		})
	})
	for _, call := range []string{"Store.CitingVersions", "Tenders.Lock", "Store.ChainSeq", "Store.DeliverableByID", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
	var cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'cause' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSourceRemoved'`, e.tender.String()).Scan(&cause))
	assert.Equal(t, "moved", cause)

	none := uuid.New()
	before := tenantRows(t, e.id.TenantID)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.SourceRemoved(ctx, e.id, e.tender, none, svcauth.SourceDeleted)
	}))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a version no Section cites notifies nobody")
}

func TestKeyFieldGapsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)
	extracted := func(missing, present []string) func(int) error {
		return func(int) error {
			return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
				return svc.KeyFieldsExtracted(ctx, tenant, e.tender, missing, present)
			})
		}
	}
	failed := sweepInSubtest(t, "raise", f, tenant, extracted([]string{"bid_bond"}, nil))
	for _, call := range []string{"Crypto.Encrypt", "Evidence.Append", "Store.Gaps"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, []string{"open"}, keyGapStates(t, e.tender, "bid_bond"))

	failed = sweepInSubtest(t, "close", f, tenant, extracted(nil, []string{"bid_bond"}))
	assert.Contains(t, failed, "Store.CloseGap")
	assert.Equal(t, []string{"closed"}, keyGapStates(t, e.tender, "bid_bond"), "a field that now has an outcome closes its gap")
}

func TestStageNodeAndRoleReadsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)

	var owned bool
	failed := sweepInSubtest(t, "tier-node", f, tenant, func(int) error {
		var err error
		owned, err = svc.NodeOwned(e.ctx, tenant, e.tender, e.stage, "Eng/Prep")
		return err
	})
	assert.Contains(t, failed, "Reads.DeliverablesOfStage")
	assert.True(t, owned, "a tier node of a Deliverable of the Stage")

	failed = sweepInSubtest(t, "other-node", f, tenant, func(int) error {
		var err error
		owned, err = svc.NodeOwned(e.ctx, tenant, e.tender, e.stage, "Eng/Elsewhere")
		return err
	})
	assert.Contains(t, failed, "Store.Questions")
	assert.False(t, owned, "a node of neither a Deliverable nor a question")

	var role string
	failed = sweepInSubtest(t, "role", f, tenant, func(int) error {
		got, err := svc.DeliverableRole(e.ctx, tenant, e.tender, e.deliverable)
		role = got.Role
		return err
	})
	for _, call := range []string{"Store.DeliverableByID", "Tenders.Stage", "Profiles.Pinned"} {
		assert.Contains(t, failed, call)
	}
	assert.Empty(t, role, "the profile names no role for this Deliverable")
	_, err := e.svc.DeliverableRole(e.ctx, tenant, uuid.New(), e.deliverable)
	assert.Error(t, err, "a Deliverable of another Tender is not found")

	version := uuid.New()
	var depends bool
	failed = sweepInSubtest(t, "depends", f, tenant, func(int) error {
		var err error
		depends, err = svc.SectionsDependOn(e.ctx, tenant, e.tender, version)
		return err
	})
	assert.Contains(t, failed, "Store.SectionsWrittenAgainst")
	assert.False(t, depends)
}
