//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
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
		regime := "public"
		in, err := svc.PrepareRequiredDocuments(e.ctx, e.id.TenantID, &regime)
		if err != nil {
			return err
		}
		return tx.RunInTx(e.ctx, func(ctx context.Context) error { return svc.CheckRequiredDocuments(ctx, e.id, e.tender, in) })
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
	notice := removalNotice(t, e, e.svc, removed)
	f := newArmedFaults(t)
	svc := e.failing(f)

	failed := sweepInSubtest(t, "removed", f, e.id.TenantID, func(int) error {
		return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
			return svc.SourceRemoved(ctx, e.id, e.tender, removed, svcauth.SourceMoved, notice)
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
		return e.svc.SourceRemoved(ctx, e.id, e.tender, none, svcauth.SourceDeleted, removalNotice(t, e, e.svc, none))
	}))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a version no Section cites notifies nobody")
}

// removalNotice reads the citation notice of a removed version as a delete does, before its transaction.
func removalNotice(t *testing.T, e *reviewEnv, svc *svcauth.Authoring, removed uuid.UUID) portdoc.SourceRecipients {
	t.Helper()
	tender, err := e.deps.Tenders.Load(e.ctx, e.id, e.tender, access.LevelEdit, false)
	require.NoError(t, err)
	notice, err := svc.RemovalNotice(e.ctx, e.id, tender.ID, tender.Restricted, removed)
	require.NoError(t, err)
	return notice
}

// txPeers is the workflow engine and the grant check, noting whether each call ran inside a transaction.
type txPeers struct {
	portlc.WorkflowEngine
	inTx []bool
}

func (p *txPeers) note(ctx context.Context) {
	_, in := postgres.TxFrom(ctx)
	p.inTx = append(p.inTx, in)
}

func (p *txPeers) OpenSteps(ctx context.Context, id identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	p.note(ctx)
	return p.WorkflowEngine.OpenSteps(ctx, id, instanceID, assignee)
}

func (p *txPeers) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: access.LevelView}, nil
}

func (p *txPeers) BatchCheck(ctx context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	p.note(ctx)
	out := make([]access.Grant, len(pairs))
	for i := range out {
		out[i] = access.Grant{Level: access.LevelView}
	}
	return out, nil
}

func TestSectionSourceNoticeMakesItsPeerCallsOutsideTheTransaction(t *testing.T) {
	e := newReviewEnv(t)
	scope := e.section(t, "scope")
	got, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	removed := uuid.New()
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+removed.String()+`'::uuid] WHERE id = '`+got.Version.ID.String()+`'`)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	peers := &txPeers{WorkflowEngine: e.engine}
	deps := e.deps
	deps.Engine, deps.Grants = peers, peers
	svc := svcauth.New(deps)

	notice, err := svc.RemovalNotice(e.ctx, e.id, e.tender, true, removed)
	require.NoError(t, err)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		return svc.SourceRemoved(ctx, e.id, e.tender, removed, svcauth.SourceDeleted, notice)
	}))
	require.NotEmpty(t, peers.inTx, "the notice reads the step holders and checks their grants")
	assert.Equal(t, []bool{false, false}, peers.inTx, "one step read and one grant check, both before the transaction (§10.1 rule 2)")
	var recipients string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSourceRemoved'`, e.tender.String()).Scan(&recipients))
	assert.Contains(t, recipients, e.preparator.UserID.String(), "a restricted Tender's notice names the step holders its grant check confirms")
	assert.NotContains(t, recipients, "department")
}

// failingPeers is a workflow engine and a grant check that answer nothing but an error.
type failingPeers struct{ portlc.WorkflowEngine }

func (failingPeers) OpenSteps(context.Context, identity.Identity, *uuid.UUID, *uuid.UUID) ([]portlc.Step, error) {
	return nil, errors.New("engine down")
}

func (failingPeers) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: access.LevelView}, nil
}

func (failingPeers) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, errors.New("grants down")
}

func TestSectionSourceNoticeWithThePeersDownNamesNoHolderOfARestrictedTender(t *testing.T) {
	e := newReviewEnv(t)
	got, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope.", "s1")
	require.NoError(t, err)
	removed := uuid.New()
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+removed.String()+`'::uuid] WHERE id = '`+got.Version.ID.String()+`'`)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	deps := e.deps
	deps.Engine, deps.Grants = failingPeers{e.engine}, failingPeers{}

	notice, err := svcauth.New(deps).RemovalNotice(e.ctx, e.id, e.tender, true, removed)

	require.NoError(t, err, "the removal goes on")
	require.Len(t, notice, 1)
	for _, recipients := range notice {
		assert.Empty(t, recipients)
	}
}

func TestSectionSourceNoticeOfATenderRestrictedSinceItWasReadNamesNoHolder(t *testing.T) {
	e := newReviewEnv(t)
	got, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope.", "s1")
	require.NoError(t, err)
	removed := uuid.New()
	asReplica(t, `UPDATE content_version SET cited_document_version_ids = ARRAY['`+removed.String()+`'::uuid] WHERE id = '`+got.Version.ID.String()+`'`)
	notice := removalNotice(t, e, e.svc, removed)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)

	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.SourceRemoved(ctx, e.id, e.tender, removed, svcauth.SourceDeleted, notice)
	}))
	var recipients string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' ->> 'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSectionSourceRemoved'`, e.tender.String()).Scan(&recipients))
	assert.JSONEq(t, `[]`, recipients, "the department and the unchecked holders are left out of a notice on a restricted Tender")
}

func TestKeyFieldGapsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)
	var sealed []portdoc.SealedKeyGap
	seal := func(int) (err error) {
		sealed, err = svc.SealKeyGaps(e.ctx, tenant, []string{"bid_bond"})
		return err
	}
	assert.Contains(t, sweepInSubtest(t, "seal", f, tenant, seal), "Crypto.Encrypt")
	extracted := func(missing []portdoc.SealedKeyGap, present []string) func(int) error {
		return func(int) error {
			return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
				return svc.KeyFieldsExtracted(ctx, tenant, e.tender, missing, present)
			})
		}
	}
	failed := sweepInSubtest(t, "raise", f, tenant, extracted(sealed, nil))
	for _, call := range []string{"Evidence.Append", "Store.Gaps"} {
		assert.Contains(t, failed, call)
	}
	assert.NotContains(t, failed, "Crypto.Encrypt", "the gap text is sealed before the completion's transaction takes the Tender lock")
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
