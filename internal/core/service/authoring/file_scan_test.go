package authoring

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// fileScanEnv is one native-file Deliverable whose current version waits for its scan. The call named by fail answers
// an error.
type fileScanEnv struct {
	svc  *Authoring
	fail string

	tenant      uuid.UUID
	tender      lifecycle.Tender
	deliverable authoring.Deliverable
	section     authoring.Section
	version     authoring.ContentVersion
	artifact    uuid.UUID
	owner       uuid.UUID
	holder      uuid.UUID
	instance    *uuid.UUID
	tenders     *lifecyclemocks.MockTenderAccess

	allowed bool
	sealed  bool
	pending bool

	entries []string
	events  []port.Event
	moved   []authoring.SectionState
	voided  []string
	locked  []uuid.UUID
}

func (e *fileScanEnv) err(name string) error {
	if e.fail == name {
		return assert.AnError
	}
	return nil
}

func newFileScanEnv(t *testing.T) *fileScanEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	e := &fileScanEnv{tenant: uuid.New(), artifact: uuid.New(), owner: uuid.New(), holder: uuid.New(), allowed: true}
	e.tender = lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateActive}
	owner := e.owner
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender.ID, StageID: uuid.New(), NativeFile: true, OwnerUserID: &owner,
		State: authoring.DeliverableInPreparation, Nodes: authoring.NodeKeys{Prepare: new("Fin/Prepare"), Review: new("Fin/Review")},
	}
	versionID := uuid.New()
	e.section = authoring.Section{
		ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID, State: authoring.SectionDrafting,
		Tiers: []authoring.Tier{authoring.TierPrepare, authoring.TierReview}, CurrentContentVersionID: &versionID,
	}
	e.version = authoring.ContentVersion{ID: versionID, TenantID: e.tenant, SectionID: e.section.ID, AuthorID: uuid.New()}

	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
			return e.tender, e.err("tender")
		}).AnyTimes()
	store, reads := authoringmocks.NewMockStore(ctrl), authoringmocks.NewMockReadStore(ctrl)
	store.EXPECT().ContentVersionRow(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (authoring.ContentVersion, error) {
			return e.version, e.err("version")
		}).AnyTimes()
	reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender.ID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.Section, error) {
			return e.section, e.err("section")
		}).AnyTimes()
	reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender.ID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.Deliverable, error) {
			return e.deliverable, e.err("deliverable")
		}).AnyTimes()
	instance := uuid.New()
	e.instance, e.tenders = &instance, tenders
	reads.EXPECT().StageInstance(gomock.Any(), e.tenant, gomock.Any()).Return(&instance, nil).AnyTimes()
	store.EXPECT().LockDeliverable(gomock.Any(), e.tenant, e.tender.ID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, id uuid.UUID) (authoring.Deliverable, error) {
			e.locked = append(e.locked, id)
			return e.deliverable, e.err("lock deliverable")
		}).AnyTimes()
	store.EXPECT().LockSections(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) ([]authoring.Section, error) {
			return []authoring.Section{e.section}, e.err("lock sections")
		}).AnyTimes()
	store.EXPECT().LockSection(gomock.Any(), e.tenant, e.tender.ID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.Section, error) {
			return e.section, e.err("lock section")
		}).AnyTimes()
	store.EXPECT().MoveSection(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, s authoring.Section, to authoring.SectionState, tier authoring.Tier) (authoring.Section, error) {
			e.moved = append(e.moved, to)
			s.State, s.TierReached = to, tier
			return s, e.err("move section")
		}).AnyTimes()
	store.EXPECT().MoveDeliverable(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, d authoring.Deliverable, to authoring.DeliverableState) (authoring.Deliverable, error) {
			d.State = to
			return d, e.err("move deliverable")
		}).AnyTimes()

	engine := lifecyclemocks.NewMockWorkflowEngine(ctrl)
	engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), &instance, (*uuid.UUID)(nil)).Return(
		[]portlc.Step{{ID: uuid.New(), NodeKey: "Fin/Prepare", Status: "READY", Holders: []uuid.UUID{e.holder, e.version.AuthorID}}}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i := range out {
				if e.allowed {
					out[i] = access.Grant{Level: access.LevelView}
				}
			}
			return out, nil
		}).AnyTimes()
	artifacts, seals := authoringmocks.NewMockArtifacts(ctrl), authoringmocks.NewMockArtifactSeals(ctrl)
	artifacts.EXPECT().Live(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]portauth.ArtifactSummary, error) {
			return map[uuid.UUID]portauth.ArtifactSummary{e.deliverable.ID: {ID: e.artifact}}, e.err("live")
		}).AnyTimes()
	artifacts.EXPECT().Void(gomock.Any(), e.tenant, e.tender.ID, e.deliverable.ID, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, _ uuid.UUID, cause string, _ evidence.Actor, _ string) (uuid.UUID, error) {
			e.voided = append(e.voided, cause)
			return e.artifact, e.err("void")
		}).AnyTimes()
	seals.EXPECT().SealStored(gomock.Any(), e.tenant, e.artifact).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return e.sealed, e.err("sealed") }).AnyTimes()
	seals.EXPECT().ApprovalPending(gomock.Any(), e.tenant, e.artifact).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return e.pending, e.err("pending") }).AnyTimes()

	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.Equal(t, evidence.ActorSystem, d.Actor.Kind)
		e.entries = append(e.entries, d.EntryType)
		return evidence.Entry{Seq: int64(len(e.entries))}, e.err(d.EntryType)
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		e.events = append(e.events, events...)
		return e.err("enqueue")
	}).AnyTimes()

	e.svc = New(Deps{
		Tx: tx, Tenders: tenders, Store: store, Reads: reads, Engine: engine, Grants: grants, Artifacts: artifacts,
		ArtifactSeals: seals, Evidence: log, Outbox: outbox,
	})
	e.svc.now = func() time.Time { return now }
	return e
}

func (e *fileScanEnv) ids() []uuid.UUID { return []uuid.UUID{e.version.ID} }

func (e *fileScanEnv) notice() authoring.FileNotice {
	return authoring.FileNotice{
		Users:   map[uuid.UUID][]uuid.UUID{e.version.ID: {e.version.AuthorID}},
		Holders: map[uuid.UUID][]uuid.UUID{e.version.ID: {e.holder}},
	}
}

func (e *fileScanEnv) payload(t *testing.T, i int) map[string]any {
	t.Helper()
	p, ok := e.events[i].Payload.(map[string]any)
	require.True(t, ok)
	return p
}

func (e *fileScanEnv) eventUsers(t *testing.T, i int) []string {
	t.Helper()
	var users []string
	for _, r := range e.payload(t, i)["recipients"].([]map[string]any) {
		if r["kind"] == "user" {
			users = append(users, r["id"].(string))
		}
	}
	return users
}

// §7.3.7 step 15: the recipients and the sealed object are read before the verdict's transaction.
func TestPrepareFiles(t *testing.T) {
	for name, c := range map[string]struct {
		restricted, allowed bool
		users, holders      int
	}{
		"an ordinary Tender":                             {users: 2, holders: 1},
		"a restricted Tender names the confirmed users":  {restricted: true, allowed: true, users: 2, holders: 1},
		"a restricted Tender names nobody without grant": {restricted: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFileScanEnv(t)
			e.tender.Restricted, e.allowed, e.sealed = c.restricted, c.allowed, true

			notice, err := e.svc.PrepareFiles(context.Background(), e.tenant, e.tender.ID, e.ids())

			require.NoError(t, err)
			assert.Len(t, notice.Users[e.version.ID], c.users)
			assert.Len(t, notice.Holders[e.version.ID], c.holders)
			assert.True(t, notice.SealStored[e.deliverable.ID])
		})
	}
	for _, fail := range []string{"tender", "version", "section", "deliverable", "live"} {
		t.Run("a failed read of the "+fail, func(t *testing.T) {
			e := newFileScanEnv(t)
			e.fail = fail

			_, err := e.svc.PrepareFiles(context.Background(), e.tenant, e.tender.ID, e.ids())

			assert.ErrorIs(t, err, assert.AnError)
		})
	}
}

// §10.2: the Deliverable and its Sections are locked before the file rows, each Deliverable once and in id order.
func TestLockFiles(t *testing.T) {
	e := newFileScanEnv(t)

	require.NoError(t, e.svc.LockFiles(context.Background(), e.tenant, e.tender.ID, []uuid.UUID{e.version.ID, uuid.New()}))

	assert.Equal(t, []uuid.UUID{e.deliverable.ID}, e.locked)
	assert.True(t, bytes.Equal(e.locked[0][:], e.deliverable.ID[:]))

	for _, fail := range []string{"version", "lock deliverable", "lock sections"} {
		e := newFileScanEnv(t)
		e.fail = fail
		assert.ErrorIs(t, e.svc.LockFiles(context.Background(), e.tenant, e.tender.ID, e.ids()), assert.AnError, fail)
	}
}

// §7.3.7 step 15: a current version of an open Tender moves its Section; any cleared version is recorded.
func TestFilesCleared(t *testing.T) {
	run := func(e *fileScanEnv) error {
		return e.svc.FilesCleared(context.Background(), e.tenant, e.tender.ID, e.ids(), e.notice())
	}
	t.Run("the current version moves the Section and announces it", func(t *testing.T) {
		e := newFileScanEnv(t)

		require.NoError(t, run(e))

		assert.Equal(t, []authoring.SectionState{authoring.SectionInReview}, e.moved)
		assert.Equal(t, []string{authoring.EntryContentCleared}, e.entries)
		require.Len(t, e.events, 1)
		assert.Equal(t, authoring.EventSectionSubmitted, e.events[0].Type)
		assert.Equal(t, []string{e.holder.String()}, e.eventUsers(t, 0))
		assert.Equal(t, false, e.payload(t, 0)["from_generation"])
	})
	t.Run("a Deliverable still Not started moves too", func(t *testing.T) {
		e := newFileScanEnv(t)
		e.deliverable.State = authoring.DeliverableNotStarted

		require.NoError(t, run(e))

		assert.Equal(t, []string{authoring.EntryDeliverableMoved, authoring.EntryContentCleared}, e.entries)
	})
	for name, change := range map[string]func(e *fileScanEnv){
		"a replaced version":      func(e *fileScanEnv) { e.section.CurrentContentVersionID = new(uuid.New()) },
		"a closed Tender":         func(e *fileScanEnv) { e.tender.State = lifecycle.StateLapsed },
		"a Deliverable in review": func(e *fileScanEnv) { e.deliverable.State = authoring.DeliverableInReview },
		"an abandoned Section":    func(e *fileScanEnv) { e.section.State = authoring.SectionAbandoned },
	} {
		t.Run(name+" moves nothing", func(t *testing.T) {
			e := newFileScanEnv(t)
			change(e)

			require.NoError(t, run(e))

			assert.Empty(t, e.moved)
			assert.Empty(t, e.events)
			assert.Equal(t, []string{authoring.EntryContentCleared}, e.entries)
		})
	}
	for _, fail := range []string{
		"tender", "version", "lock section", "lock deliverable", "move section", "move deliverable",
		authoring.EntryContentCleared, "enqueue",
	} {
		t.Run("a failed "+fail, func(t *testing.T) {
			e := newFileScanEnv(t)
			e.fail = fail
			if fail == "move deliverable" {
				e.deliverable.State = authoring.DeliverableNotStarted
			}

			assert.ErrorIs(t, run(e), assert.AnError)
		})
	}
}

// §7.3.7 step 16: submission, review, render and approval rely on clean files only.
func TestStepsThatRelyOnAFile(t *testing.T) {
	name := "bond.pdf"
	for state, code := range map[authoring.ScanState]errcode.Code{
		authoring.ScanPending:  errcode.DocumentScanPending,
		authoring.ScanInfected: errcode.DocumentBlocked,
	} {
		setup := func(t *testing.T) (*fileScanEnv, *authoringmocks.MockReadStore, authoring.Deliverable, authoring.Section, authoring.ContentVersion) {
			t.Helper()
			e := newFileScanEnv(t)
			v, sec := e.version, e.section
			v.FileName, v.ScanState = &name, state
			reads := authoringmocks.NewMockReadStore(gomock.NewController(t))
			reads.EXPECT().Sections(gomock.Any(), e.tenant, e.deliverable.ID, 0, sectionReadLimit).Return([]authoring.Section{sec}, nil).AnyTimes()
			reads.EXPECT().ContentVersionsByID(gomock.Any(), e.tenant, []uuid.UUID{v.ID}).Return(
				map[uuid.UUID]authoring.ContentVersion{v.ID: v}, nil).AnyTimes()
			e.svc.d.Reads = reads
			return e, reads, e.deliverable, sec, v
		}
		t.Run(string(state)+" render", func(t *testing.T) {
			e, _, d, _, _ := setup(t)

			_, err := e.svc.RenderSource(context.Background(), e.tenant, d)

			assertCode(t, err, code)
		})
		t.Run(string(state)+" submission for review", func(t *testing.T) {
			e, reads, d, _, _ := setup(t)
			owning := uuid.New()
			d.OwningDepartmentID, d.RecordVersion = owning, 3
			caller := identity.Identity{TenantID: e.tenant, UserID: e.holder, Departments: map[uuid.UUID]identity.Level{owning: identity.LevelPreparator}}
			reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender.ID, d.ID).Return(d, nil)
			reads.EXPECT().StageInstance(gomock.Any(), e.tenant, d.StageID).Return(e.instance, nil)
			e.tenders.EXPECT().Load(gomock.Any(), caller, e.tender.ID, access.LevelEdit, true).Return(e.tender, nil)

			_, _, err := e.svc.SubmitForReview(context.Background(), caller, nil, e.tender.ID, d.ID, d.RecordVersion)

			assertCode(t, err, code)
		})
		t.Run(string(state)+" review approve", func(t *testing.T) {
			e, reads, d, sec, v := setup(t)
			sec.State, sec.TierReached = authoring.SectionInReview, authoring.TierPrepare
			reads.EXPECT().TwoPersonRule(gomock.Any(), e.tenant).Return(false, nil)

			_, err := e.svc.reviewed(context.Background(), identity.Identity{TenantID: e.tenant},
				target{tender: e.tender, section: sec, deliverable: d}, OutcomeInput{Tier: authoring.TierReview, Approve: true, ContentVersionID: v.ID})

			assertCode(t, err, code)
		})
		t.Run(string(state)+" approval", func(t *testing.T) {
			e, _, d, _, _ := setup(t)
			d.State = authoring.DeliverableAwaitingApproval
			e.deliverable = d

			_, err := e.svc.Approved(context.Background(), identity.Identity{TenantID: e.tenant}, d)

			assertCode(t, err, code)
		})
	}
}

// §7.3.7 step 13.
func TestFilesBlocked(t *testing.T) {
	run := func(e *fileScanEnv, late bool) error {
		var lates []uuid.UUID
		if late {
			lates = e.ids()
		}
		notice := e.notice()
		notice.Users[e.version.ID] = []uuid.UUID{e.version.AuthorID, e.owner}
		notice.SealStored = map[uuid.UUID]bool{e.deliverable.ID: e.sealed}
		return e.svc.FilesBlocked(context.Background(), e.tenant, e.tender.ID, e.ids(), lates, "malware_found", notice)
	}
	t.Run("a first answer tells the author and moves nothing", func(t *testing.T) {
		e := newFileScanEnv(t)

		require.NoError(t, run(e, false))

		assert.Equal(t, []string{authoring.EntryContentBlocked}, e.entries)
		require.Len(t, e.events, 1)
		assert.Equal(t, "TenderDocumentQuarantined", e.events[0].Type)
		assert.Equal(t, e.version.ID, e.payload(t, 0)["content_version_id"])
		assert.Equal(t, []string{e.version.AuthorID.String()}, e.eventUsers(t, 0))
		assert.Empty(t, e.voided)
		assert.Empty(t, e.moved)
	})
	t.Run("a late answer voids the artifact and tells the owner too", func(t *testing.T) {
		e := newFileScanEnv(t)

		require.NoError(t, run(e, true))

		assert.Equal(t, []string{"file_blocked"}, e.voided)
		assert.Equal(t, []string{e.version.AuthorID.String(), e.owner.String()}, e.eventUsers(t, 0))
	})
	for name, change := range map[string]func(e *fileScanEnv){
		"with its sealed object stored": func(e *fileScanEnv) { e.sealed = true },
		"with an approval pending":      func(e *fileScanEnv) { e.pending = true },
	} {
		t.Run("a late answer leaves an artifact "+name, func(t *testing.T) {
			e := newFileScanEnv(t)
			change(e)

			require.NoError(t, run(e, true))

			assert.Empty(t, e.voided)
		})
	}
	t.Run("a restricted Tender names only the confirmed users", func(t *testing.T) {
		e := newFileScanEnv(t)
		e.tender.Restricted = true
		notice := e.notice()
		notice.Users[e.version.ID] = nil

		require.NoError(t, e.svc.FilesBlocked(context.Background(), e.tenant, e.tender.ID, e.ids(), nil, "too_large", notice))

		assert.Empty(t, e.eventUsers(t, 0))
	})
	for _, fail := range []string{"tender", "version", "live", "pending", "void", authoring.EntryContentBlocked, "enqueue"} {
		t.Run("a failed "+fail, func(t *testing.T) {
			e := newFileScanEnv(t)
			e.fail = fail

			assert.ErrorIs(t, run(e, true), assert.AnError)
		})
	}
}
