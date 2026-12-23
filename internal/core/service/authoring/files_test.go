package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	authoringUploadKey      = "upload-key"
	authoringUploadPrepare  = "Eng/Prep"
	authoringUploadReview   = "Eng/Review"
	authoringUploadMaxBytes = int64(1 << 20)
)

// authoringUploadStage orders the calls FileUploadURL makes, so a case names the last one it reaches.
type authoringUploadStage int

const (
	uploadTender authoringUploadStage = iota
	uploadDeliverable
	uploadSections
	uploadInstance
	uploadSteps
	uploadClaim
	uploadComplete
	uploadEncrypt
	uploadStoreRecord
	uploadPresign
)

// authoringUploadEnv wires FileUploadURL over strict fakes: a call a case does not expect fails the test.
type authoringUploadEnv struct {
	svc      *Authoring
	tenders  *lifecyclemocks.MockTenderAccess
	reads    *authoringmocks.MockReadStore
	engine   *lifecyclemocks.MockWorkflowEngine
	keys     *mocks.MockIdempotencyStore
	crypto   *mocks.MockEncrypter
	store    *authoringmocks.MockStore
	objects  *mocks.MockObjectStore
	tenant   uuid.UUID
	tender   lifecycle.Tender
	uploadID uuid.UUID
	instance uuid.UUID
	now      time.Time
	caller   identity.Identity
	owning   uuid.UUID

	deliverable authoring.Deliverable
	sections    []authoring.Section
	// hasInstance false answers the stage with no workflow instance.
	hasInstance bool
	steps       []portlc.Step
	request     FileUpload

	through authoringUploadStage
	failure error
	stored  uploadRecord
}

func newAuthoringUploadEnv(t *testing.T) *authoringUploadEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &authoringUploadEnv{
		tenders:     lifecyclemocks.NewMockTenderAccess(ctrl),
		reads:       authoringmocks.NewMockReadStore(ctrl),
		engine:      lifecyclemocks.NewMockWorkflowEngine(ctrl),
		keys:        mocks.NewMockIdempotencyStore(ctrl),
		crypto:      mocks.NewMockEncrypter(ctrl),
		store:       authoringmocks.NewMockStore(ctrl),
		objects:     mocks.NewMockObjectStore(ctrl),
		tenant:      uuid.New(),
		uploadID:    uuid.New(),
		instance:    uuid.New(),
		owning:      uuid.New(),
		now:         time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
		hasInstance: true,
		through:     uploadPresign,
	}
	e.tender = lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateActive}
	e.caller = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{e.owning: identity.LevelPreparator}}
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender.ID, StageID: uuid.New(), NativeFile: true, OwningDepartmentID: e.owning,
		State: authoring.DeliverableNotStarted, Nodes: authoring.NodeKeys{Prepare: new(authoringUploadPrepare), Review: new(authoringUploadReview)},
	}
	e.sections = []authoring.Section{{ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID, Tiers: []authoring.Tier{}, State: authoring.SectionNotStarted}}
	e.request = FileUpload{FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: 3, SHA256: "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"}
	e.svc = New(Deps{
		Tx: tx, Reads: e.reads, Tenders: e.tenders, Engine: e.engine, Crypto: e.crypto, Store: e.store, Objects: e.objects,
		Writes: write.NewRunner(tx, e.keys), FileMaxBytes: authoringUploadMaxBytes,
	})
	e.svc.newID = func() uuid.UUID { return e.uploadID }
	e.svc.now = func() time.Time { return e.now }
	return e
}

// tiered makes the first Section declare the Prepare tier and puts the caller on the open Prepare step.
func (e *authoringUploadEnv) tiered() {
	e.sections[0].Tiers = []authoring.Tier{authoring.TierPrepare}
	e.steps = []portlc.Step{{ID: uuid.New(), InstanceID: e.instance, NodeKey: authoringUploadPrepare, Status: "READY", Holders: []uuid.UUID{e.caller.UserID}}}
}

func (e *authoringUploadEnv) selected() *authoring.Section {
	for i := range e.sections {
		if (e.request.SectionID == nil && e.deliverable.NativeFile) || (e.request.SectionID != nil && e.sections[i].ID == *e.request.SectionID) {
			return &e.sections[i]
		}
	}
	return nil
}

// at is the error a call answers: the case's failure on its last stage, none on an earlier one.
func (e *authoringUploadEnv) at(s authoringUploadStage) error {
	if s == e.through {
		return e.failure
	}
	return nil
}

// wire expects every call up to the case's last stage.
func (e *authoringUploadEnv) wire() {
	reach := func(s authoringUploadStage) bool { return s <= e.through }
	ctx := gomock.Any()
	e.keys.EXPECT().Lookup(ctx, e.tenant, authoringUploadKey).Return(nil, nil)
	if reach(uploadTender) {
		e.tenders.EXPECT().Load(ctx, e.caller, e.tender.ID, access.LevelEdit, true).Return(e.tender, e.at(uploadTender))
	}
	if reach(uploadDeliverable) {
		e.reads.EXPECT().Deliverable(ctx, e.tenant, e.tender.ID, e.deliverable.ID).Return(e.deliverable, e.at(uploadDeliverable))
	}
	if reach(uploadSections) {
		e.reads.EXPECT().Sections(ctx, e.tenant, e.deliverable.ID, 0, sectionReadLimit).Return(e.sections, e.at(uploadSections))
	}
	if s := e.selected(); s != nil && len(s.Tiers) > 0 {
		var instance *uuid.UUID
		if e.hasInstance {
			instance = &e.instance
		}
		if reach(uploadInstance) {
			e.reads.EXPECT().StageInstance(ctx, e.tenant, e.deliverable.StageID).Return(instance, e.at(uploadInstance))
		}
		if reach(uploadSteps) && instance != nil {
			e.engine.EXPECT().OpenSteps(ctx, e.caller, instance, (*uuid.UUID)(nil)).Return(e.steps, e.at(uploadSteps))
		}
	}
	key := &write.Key{Value: authoringUploadKey, Fingerprint: "fp"}
	if reach(uploadClaim) {
		e.keys.EXPECT().Claim(ctx, e.tenant, key.Value, key.Fingerprint, gomock.Any()).Return(nil, e.at(uploadClaim))
	}
	if reach(uploadComplete) {
		e.keys.EXPECT().Complete(ctx, e.tenant, key.Value, idempotency.Result{Status: 201, Type: resultFileUpload, ID: e.uploadID}).Return(e.at(uploadComplete))
	}
	if reach(uploadEncrypt) {
		e.crypto.EXPECT().Encrypt(ctx, e.tenant, tableUpload, e.uploadID, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
				if err := json.Unmarshal(plain, &e.stored); err != nil {
					return "", err
				}
				return "protected", e.at(uploadEncrypt)
			})
	}
	if reach(uploadStoreRecord) {
		e.store.EXPECT().SetUploadRecord(ctx, e.tenant, key.Value, "protected").Return(e.at(uploadStoreRecord))
	}
	if reach(uploadPresign) {
		e.objects.EXPECT().PresignPut(ctx, authoring.FileObjectKey(e.tenant, e.sections[0].ID, e.uploadID), "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=", e.request.SizeBytes, uploadTTL).
			Return(port.PresignedPut{URL: "https://objects.test/put"}, e.at(uploadPresign))
	}
}

func (e *authoringUploadEnv) upload() (UploadURL, error) {
	e.wire()
	return e.svc.FileUploadURL(context.Background(), e.caller, &write.Key{Value: authoringUploadKey, Fingerprint: "fp"}, e.tender.ID, e.deliverable.ID, e.request)
}

func TestFileUploadURL_AllowedCaller_RecordsTheUploadOnTheChosenSection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		arrange func(e *authoringUploadEnv)
	}{
		{"a non-native Deliverable, a Section without tiers named by id and a caller in the owning department", func(e *authoringUploadEnv) {
			e.deliverable.NativeFile = false
			e.request.SectionID = &e.sections[0].ID
		}},
		{"a tiered Section and the open Prepare step holder at preparator level in the owning department", func(e *authoringUploadEnv) { e.tiered() }},
		{"a Deliverable already in preparation", func(e *authoringUploadEnv) { e.deliverable.State = authoring.DeliverableInPreparation }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringUploadEnv(t)
			tc.arrange(e)

			got, err := e.upload()

			require.NoError(t, err)
			assert.Equal(t, e.uploadID, got.ID)
			assert.Equal(t, "https://objects.test/put", got.Put.URL)
			assert.Equal(t, e.now.Add(uploadTTL), got.ExpiresAt)
			assert.Equal(t, authoringUploadMaxBytes, got.MaxBytes)
			assert.Equal(t, uploadRecord{
				DeliverableID: e.deliverable.ID, SectionID: e.sections[0].ID, FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: 3,
				SHA256: e.request.SHA256, ObjectKey: authoring.FileObjectKey(e.tenant, e.sections[0].ID, e.uploadID),
			}, e.stored, "the stored record names the Section the file belongs to")
		})
	}
}

func TestFileUploadURL_Refused_AnswersItsCodeAndStopsAtTheLastCallMade(t *testing.T) {
	t.Parallel()
	down := errors.New("database down")
	cases := []struct {
		name    string
		arrange func(e *authoringUploadEnv)
		through authoringUploadStage
		failure error
		want    errcode.Code
		raw     bool
	}{
		{name: "a Tender in a closed state", through: uploadTender, want: errcode.TenderClosed,
			arrange: func(e *authoringUploadEnv) { e.tender.State = lifecycle.StateDeclined }},
		{name: "a Tender with a terminal time", through: uploadTender, want: errcode.TenderClosed,
			arrange: func(e *authoringUploadEnv) { e.tender.TerminalAt = new(e.now) }},
		{name: "a Deliverable that does not exist under the Tender", through: uploadDeliverable, failure: authoring.ErrNotFound, want: errcode.DeliverableNotFound},
		{name: "a tiered Section and a Prepare step holder with no level in the owning department", through: uploadSections, want: errcode.RoleInsufficient,
			arrange: func(e *authoringUploadEnv) {
				e.tiered()
				e.caller.Departments = map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}
			}},
		{name: "a tiered Section and a caller who holds no Prepare step", through: uploadSteps, want: errcode.NotStepHolder,
			arrange: func(e *authoringUploadEnv) { e.tiered(); e.steps[0].Holders = []uuid.UUID{uuid.New()} }},
		{name: "a tiered Section and a Prepare step the caller held that is completed", through: uploadSteps, want: errcode.NotStepHolder,
			arrange: func(e *authoringUploadEnv) { e.tiered(); e.steps[0].Status = "COMPLETED" }},
		{name: "a tiered Section and a caller who holds only the Review step", through: uploadSteps, want: errcode.NotStepHolder,
			arrange: func(e *authoringUploadEnv) { e.tiered(); e.steps[0].NodeKey = authoringUploadReview }},
		{name: "a tiered Section and a Stage with no workflow instance", through: uploadInstance, want: errcode.NotStepHolder,
			arrange: func(e *authoringUploadEnv) { e.tiered(); e.hasInstance = false }},
		{name: "a tiered Section while the workflow engine's open-steps read fails", through: uploadSteps, failure: down, want: errcode.WorkflowEngineUnavailable,
			arrange: func(e *authoringUploadEnv) { e.tiered() }},
		{name: "a submitted Deliverable", through: uploadSections, want: errcode.DeliverableStateConflict,
			arrange: func(e *authoringUploadEnv) { e.deliverable.State = authoring.DeliverableInReview }},
		{name: "an approved Deliverable", through: uploadSections, want: errcode.DeliverableStateConflict,
			arrange: func(e *authoringUploadEnv) { e.deliverable.State = authoring.DeliverableApproved }},
		{name: "an abandoned Deliverable", through: uploadSections, want: errcode.DeliverableStateConflict,
			arrange: func(e *authoringUploadEnv) { e.deliverable.State = authoring.DeliverableAbandoned }},
		{name: "an abandoned Section of a Deliverable in preparation", through: uploadSections, want: errcode.SectionStateConflict,
			arrange: func(e *authoringUploadEnv) {
				e.deliverable.State = authoring.DeliverableInPreparation
				e.sections[0].State = authoring.SectionAbandoned
			}},
		{name: "the Deliverable read failing in the database", through: uploadDeliverable, failure: down, raw: true},
		{name: "the Section read failing in the database", through: uploadSections, failure: down, raw: true},
		{name: "the Stage read failing in the database", through: uploadInstance, failure: down, raw: true,
			arrange: func(e *authoringUploadEnv) { e.tiered() }},
		{name: "the key claim failing in the database", through: uploadClaim, failure: down, raw: true},
		{name: "the key completion failing in the database", through: uploadComplete, failure: down, raw: true},
		{name: "the encryption of the upload record failing", through: uploadEncrypt, failure: errcode.New(errcode.EncryptionUnavailable, ""),
			want: errcode.EncryptionUnavailable},
		{name: "the upload record failing to store on the key row", through: uploadStoreRecord, failure: down, raw: true},
		{name: "the presign of the upload failing", through: uploadPresign, failure: down, want: errcode.ObjectStoreUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringUploadEnv(t)
			if tc.arrange != nil {
				tc.arrange(e)
			}
			e.through, e.failure = tc.through, tc.failure

			got, err := e.upload()

			require.Error(t, err)
			assert.Zero(t, got, "no upload URL is issued")
			if tc.raw {
				assert.ErrorIs(t, err, down)
				_, isCode := errcode.As(err)
				assert.False(t, isCode, "a database failure is no catalogue code, so the route answers INTERNAL_ERROR")
				return
			}
			assert.ErrorIs(t, err, errcode.New(tc.want, ""))
		})
	}
}

func TestFileSection_SectionOnASecondPage_ResolvesIt(t *testing.T) {
	ctrl := gomock.NewController(t)
	reads := authoringmocks.NewMockReadStore(ctrl)
	a := New(Deps{Reads: reads})
	tenant := uuid.New()
	tender := lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateActive}
	d := authoring.Deliverable{ID: uuid.New(), TenderID: tender.ID}
	late := authoring.Section{ID: uuid.New(), Position: sectionReadLimit + 1}

	reads.EXPECT().Deliverable(gomock.Any(), tenant, tender.ID, d.ID).Return(d, nil)
	gomock.InOrder(
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(numberedSections(1, sectionReadLimit), nil),
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, sectionReadLimit, sectionReadLimit).Return([]authoring.Section{late}, nil),
	)

	got, err := a.fileSection(context.Background(), identity.Identity{TenantID: tenant}, tender, d.ID, &late.ID)

	require.NoError(t, err)
	assert.Equal(t, late.ID, got.section.ID)
}

func TestFileUploadURL_CompletedKeyForACallerWhoLostEditAccess_IssuesNoUpload(t *testing.T) {
	t.Parallel()
	e := newAuthoringUploadEnv(t)
	key := &write.Key{Value: authoringUploadKey, Fingerprint: "fp"}
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, key.Value).Return(&idempotency.Record{
		Fingerprint: "fp", Result: &idempotency.Result{Status: 201, Type: resultFileUpload, ID: e.uploadID},
	}, nil)
	// The answer is a new upload permission, so view access is not enough. The strict store and object fakes fail the
	// test if anything is read or presigned.
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender.ID, access.LevelEdit, false).
		Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))

	_, err := e.svc.FileUploadURL(context.Background(), e.caller, key, e.tender.ID, e.deliverable.ID, e.request)

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.GrantLevelInsufficient, got.Code)
}

func TestConfirmFile_CompletedKeyWhoseVersionRowIsGone_AnswersContentVersionNotFound(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	tenant, tender, version := uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	a, tenders, _ := completedKeyService(t, tenant, version)
	reads := authoringmocks.NewMockReadStore(ctrl)
	a.d.Reads = reads
	tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
	reads.EXPECT().ContentVersionsByID(gomock.Any(), tenant, []uuid.UUID{version}).Return(map[uuid.UUID]authoring.ContentVersion{}, nil)

	_, _, err := a.ConfirmFile(context.Background(), id, &write.Key{Value: "k", Fingerprint: "f"}, tender, uuid.New(), FileConfirm{})

	assertCode(t, err, errcode.ContentVersionNotFound)
}

func TestFileUploadURL_CompletedKeyWithNoUploadRecord_RewritesTheRecordAndPresignsAgain(t *testing.T) {
	t.Parallel()
	e := newAuthoringUploadEnv(t)
	ctx := gomock.Any()
	key := &write.Key{Value: authoringUploadKey, Fingerprint: "fp"}
	e.keys.EXPECT().Lookup(ctx, e.tenant, key.Value).Return(&idempotency.Record{
		Fingerprint: "fp", Result: &idempotency.Result{Status: 201, Type: resultFileUpload, ID: e.uploadID},
	}, nil)
	e.tenders.EXPECT().Load(ctx, e.caller, e.tender.ID, access.LevelEdit, false).Return(e.tender, nil)
	e.store.EXPECT().UploadRecord(ctx, e.tenant, e.uploadID).Return("", authoring.ErrNotFound)
	e.reads.EXPECT().Deliverable(ctx, e.tenant, e.tender.ID, e.deliverable.ID).Return(e.deliverable, nil)
	e.reads.EXPECT().Sections(ctx, e.tenant, e.deliverable.ID, 0, sectionReadLimit).Return(e.sections, nil)
	e.crypto.EXPECT().Encrypt(ctx, e.tenant, tableUpload, e.uploadID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
			return "protected", json.Unmarshal(plain, &e.stored)
		})
	e.store.EXPECT().SetUploadRecord(ctx, e.tenant, key.Value, "protected").Return(nil)
	e.objects.EXPECT().PresignPut(ctx, authoring.FileObjectKey(e.tenant, e.sections[0].ID, e.uploadID), "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=", e.request.SizeBytes, uploadTTL).
		Return(port.PresignedPut{URL: "https://objects.test/put"}, nil)

	got, err := e.svc.FileUploadURL(context.Background(), e.caller, key, e.tender.ID, e.deliverable.ID, e.request)

	require.NoError(t, err)
	assert.Equal(t, e.uploadID, got.ID)
	assert.Equal(t, "https://objects.test/put", got.Put.URL)
	assert.Equal(t, uploadRecord{
		DeliverableID: e.deliverable.ID, SectionID: e.sections[0].ID, FileName: "bond.pdf", MediaType: "application/pdf", SizeBytes: 3,
		SHA256: e.request.SHA256, ObjectKey: authoring.FileObjectKey(e.tenant, e.sections[0].ID, e.uploadID),
	}, e.stored)
}
