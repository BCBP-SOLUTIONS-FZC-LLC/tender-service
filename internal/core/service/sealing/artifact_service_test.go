package sealing_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

type artDownloadRig struct {
	svc      *svcseal.ArtifactService
	sealed   *mocks.MockSealedObjects
	keys     *mocks.MockRecordKeys
	metrics  *mocks.MockMetrics
	log      *mocks.MockLogger
	id       identity.Identity
	artifact sealing.Artifact
	tender   uuid.UUID
	plain    []byte
	// key seals the one object a test builds (a key seals one content per part number, LLD §7.2.19).
	key *libenv.DataKey
}

func newArtDownloadRig(t *testing.T) *artDownloadRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tenant, tender, key := uuid.New(), uuid.New(), "tenants/t/artifacts/a/sealed.pdf"
	plain := []byte("%PDF-1.7 sealed")
	sum := sha256.Sum256(plain)
	hash := hex.EncodeToString(sum[:])
	r := &artDownloadRig{
		sealed: mocks.NewMockSealedObjects(ctrl), keys: mocks.NewMockRecordKeys(ctrl), metrics: mocks.NewMockMetrics(ctrl), log: mocks.NewMockLogger(ctrl),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New()}, tender: tender, plain: plain, key: datakey.New(t),
		artifact: sealing.Artifact{ID: uuid.New(), TenantID: tenant, DeliverableID: uuid.New(), State: sealing.ArtifactSealed, SealedObjectKey: &key, SealedHash: &hash},
	}
	store := sealingmocks.NewMockArtifactStore(ctrl)
	store.EXPECT().Artifact(gomock.Any(), tenant, r.artifact.ID).Return(r.artifact, nil)
	handoff := authoringmocks.NewMockApprovalHandoff(ctrl)
	handoff.EXPECT().Deliverable(gomock.Any(), tenant, tender, r.artifact.DeliverableID).Return(authoring.Deliverable{ID: r.artifact.DeliverableID}, nil)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, TenantID: tenant}, nil)
	r.svc = svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: tenders, Store: store, Handoff: handoff, Sealed: r.sealed, RecordKeys: r.keys, Metrics: r.metrics, Log: r.log})
	return r
}

func (r *artDownloadRig) ciphertext(t *testing.T, plain []byte) []byte {
	t.Helper()
	sealed, err := envelope.SealAll(r.key, plain)
	require.NoError(t, err)
	return sealed
}

func (r *artDownloadRig) unwrapped() {
	r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.artifact.TenantID, "artifact", r.artifact.ID, "w").Return(r.key, nil)
}

func (r *artDownloadRig) content() (svcseal.Content, error) {
	return r.svc.Content(context.Background(), r.id, r.tender, r.artifact.ID)
}

type artReadRig struct {
	svc     *svcseal.ArtifactService
	store   *sealingmocks.MockArtifactStore
	handoff *authoringmocks.MockApprovalHandoff
	id      identity.Identity
	tender  uuid.UUID
	deliv   uuid.UUID
}

func newArtReadRig(t *testing.T) *artReadRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &artReadRig{store: sealingmocks.NewMockArtifactStore(ctrl), handoff: authoringmocks.NewMockApprovalHandoff(ctrl),
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, tender: uuid.New(), deliv: uuid.New()}
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender, TenantID: r.id.TenantID}, nil)
	r.handoff.EXPECT().Deliverable(gomock.Any(), r.id.TenantID, r.tender, r.deliv).Return(authoring.Deliverable{ID: r.deliv}, nil)
	r.svc = svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: tenders, Store: r.store, Handoff: r.handoff})
	return r
}

func TestArtifactServiceGet_ApprovedWhileTheTwoPersonRuleWasOff_CarriesTheReason(t *testing.T) {
	waiver, down := uuid.New(), errors.New("encryption down")
	cases := []struct {
		name   string
		waiver *uuid.UUID
		reason *string
		err    error
	}{
		{name: "the waiver's reason", waiver: &waiver, reason: new("one estimator on site")},
		{name: "an erased reason", waiver: &waiver},
		{name: "approved with the rule on"},
		{name: "the reason cannot be read", waiver: &waiver, err: down},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newArtReadRig(t)
			a := sealing.Artifact{ID: uuid.New(), DeliverableID: r.deliv, State: sealing.ArtifactSealed, TwoPersonRuleWaiverID: tc.waiver}
			r.store.EXPECT().Artifact(gomock.Any(), r.id.TenantID, a.ID).Return(a, nil)
			if tc.waiver != nil {
				r.handoff.EXPECT().WaiverReasons(gomock.Any(), r.id.TenantID, []uuid.UUID{waiver}).Return(map[uuid.UUID]*string{waiver: tc.reason}, tc.err)
			}

			got, err := r.svc.Get(context.Background(), r.id, r.tender, a.ID)

			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.reason, got.TwoPersonRuleOffReason)
		})
	}
}

func TestArtifactServiceRender_ReplayOfACompletedKey_CarriesTheTwoPersonRuleReason(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, handoff := sealingmocks.NewMockArtifactStore(ctrl), authoringmocks.NewMockApprovalHandoff(ctrl)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tx, keys := mocks.NewMockTransactor(ctrl), mocks.NewMockIdempotencyStore(ctrl)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	tender, deliverable, waiver := uuid.New(), uuid.New(), uuid.New()
	a := sealing.Artifact{ID: uuid.New(), DeliverableID: deliverable, State: sealing.ArtifactSealed, TwoPersonRuleWaiverID: &waiver}
	done := idempotency.Result{Status: 201, Type: "artifact", ID: a.ID}
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) })
	keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(&idempotency.Record{Fingerprint: "fp", Result: &done}, nil)
	tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, TenantID: id.TenantID}, nil)
	store.EXPECT().Artifact(gomock.Any(), id.TenantID, a.ID).Return(a, nil)
	handoff.EXPECT().Deliverable(gomock.Any(), id.TenantID, tender, deliverable).Return(authoring.Deliverable{ID: deliverable}, nil)
	handoff.EXPECT().WaiverReasons(gomock.Any(), id.TenantID, []uuid.UUID{waiver}).
		Return(map[uuid.UUID]*string{waiver: new("one estimator on site")}, nil)
	svc := svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: tenders, Store: store, Handoff: handoff, Writes: write.NewRunner(tx, keys)})

	got, replayed, err := svc.Render(context.Background(), id, &write.Key{Value: "k", Fingerprint: "fp"}, tender, deliverable)

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, new("one estimator on site"), got.TwoPersonRuleOffReason)
}

func TestArtifactServiceList_ReadsTheReasonsOfAPageInOneCall(t *testing.T) {
	r := newArtReadRig(t)
	first, second := uuid.New(), uuid.New()
	r.store.EXPECT().Artifacts(gomock.Any(), r.id.TenantID, r.deliv, nil, nil, 11).Return([]sealing.Artifact{
		{ID: uuid.New(), TwoPersonRuleWaiverID: &first}, {ID: uuid.New()}, {ID: uuid.New(), TwoPersonRuleWaiverID: &second},
		{ID: uuid.New(), TwoPersonRuleWaiverID: &first},
	}, nil)
	r.handoff.EXPECT().WaiverReasons(gomock.Any(), r.id.TenantID, []uuid.UUID{first, second}).
		Return(map[uuid.UUID]*string{first: new("first"), second: new("second")}, nil)

	got, more, err := r.svc.List(context.Background(), r.id, r.tender, r.deliv, nil, nil, 10)

	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, got, 4)
	assert.Equal(t, new("first"), got[0].TwoPersonRuleOffReason)
	assert.Nil(t, got[1].TwoPersonRuleOffReason)
	assert.Equal(t, new("second"), got[2].TwoPersonRuleOffReason)
	assert.Equal(t, new("first"), got[3].TwoPersonRuleOffReason)
}

func TestArtifactServiceContent_SealedCopyFailsItsIntegrityCheck_AnswersEvidenceIntegrityFailedAndCounts(t *testing.T) {
	flipped := func(b []byte) []byte { c := bytes.Clone(b); c[len(c)-1] ^= 1; return c }
	cases := []struct {
		name   string
		reason string
		setup  func(t *testing.T, r *artDownloadRig)
	}{
		{"the sealed object is missing from the bucket", "missing", func(_ *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(nil, nil, port.ErrObjectMissing)
		}},
		{"the object carries no wrapped data key", "missing", func(t *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{}, nil)
		}},
		{"the ciphertext fails authentication", "mismatch", func(t *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(flipped(r.ciphertext(t, r.plain)), map[string]string{"wrapped-data-key": "w"}, nil)
			r.unwrapped()
		}},
		{"the opened PDF differs from the hash the row keeps", "mismatch", func(t *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(r.ciphertext(t, []byte("another PDF")), map[string]string{"wrapped-data-key": "w"}, nil)
			r.unwrapped()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newArtDownloadRig(t)
			tc.setup(t, r)
			r.metrics.EXPECT().EvidenceIntegrityFailure("artifact", tc.reason)
			if tc.name == "the ciphertext fails authentication" {
				r.metrics.EXPECT().DecryptFailure("tampered").Times(1)
			}
			r.log.EXPECT().Error(gomock.Any(), gomock.Any()).Do(func(_ string, fields map[string]any) {
				assert.Equal(t, r.artifact.ID, fields["record_id"])
			})

			got, err := r.content()

			requireCode(t, err, errcode.EvidenceIntegrityFailed)
			assert.Nil(t, got.Body, "a refused download carries no bytes")
		})
	}
}

func TestArtifactServiceContent_OutageOfAPeer_StaysUnavailableAndCountsNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, r *artDownloadRig)
		want  errcode.Code
	}{
		{"the object store read fails", func(_ *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(nil, nil, errors.New("store down"))
		}, errcode.ObjectStoreUnavailable},
		{"the key service cannot unwrap the data key", func(t *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.artifact.TenantID, "artifact", r.artifact.ID, "w").Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
		}, errcode.EncryptionUnavailable},
		{"the key service answers no data key", func(t *testing.T, r *artDownloadRig) {
			r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
			r.keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.artifact.TenantID, "artifact", r.artifact.ID, "w").Return(nil, nil)
		}, errcode.EncryptionUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newArtDownloadRig(t) // no expectation on the metrics or the log: any call fails the test
			tc.setup(t, r)

			_, err := r.content()

			requireCode(t, err, tc.want)
		})
	}
}

func TestArtifactServiceContent_SealedCopyOpened_ClosesTheDataKey(t *testing.T) {
	for _, tampered := range []bool{false, true} {
		r := newArtDownloadRig(t)
		body := r.ciphertext(t, r.plain)
		if tampered {
			body[len(body)-1] ^= 1
			r.metrics.EXPECT().DecryptFailure("tampered")
			r.metrics.EXPECT().EvidenceIntegrityFailure(gomock.Any(), gomock.Any()).AnyTimes()
			r.log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
		}
		r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(body, map[string]string{"wrapped-data-key": "w"}, nil)
		r.unwrapped()

		_, _ = r.content()

		assert.True(t, datakey.Closed(r.key), "tampered=%v", tampered)
	}
}

func TestArtifactServiceContent_IntactSealedCopy_StreamsThePDF(t *testing.T) {
	r := newArtDownloadRig(t)
	r.sealed.EXPECT().GetSealed(gomock.Any(), *r.artifact.SealedObjectKey).Return(r.ciphertext(t, r.plain), map[string]string{"wrapped-data-key": "w"}, nil)
	r.unwrapped()

	got, err := r.content()
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, r.plain, body)
}

// §7.4.11 step 4: a native file is decrypted with its bound version's key, and one the scan blocked serves nothing.
func TestArtifactServiceContent_NativeFile(t *testing.T) {
	plain := []byte("the bill of quantities")
	for _, tc := range []struct {
		name   string
		state  authoring.ScanState
		sealed bool
		want   errcode.Code
	}{
		{name: "clean", state: authoring.ScanClean},
		{name: "blocked", state: authoring.ScanInfected, want: errcode.DocumentBlocked},
		{name: "blocked under an approved artifact", state: authoring.ScanInfected, sealed: true, want: errcode.DocumentBlocked},
		{name: "waiting for its scan", state: authoring.ScanPending, want: errcode.DocumentScanPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
			tender := uuid.New()
			source := datakey.NewSource(t)
			bound := uuid.New()
			sealing1 := source.Key(bound)
			object, err := envelope.SealAll(sealing1, plain)
			require.NoError(t, err)
			sum := sha256.Sum256(plain)
			name, media, size, wrapped, objectVersion := "boq.xlsx", "application/vnd.ms-excel", int64(len(plain)), string(sealing1.Wrapped()), "v7"
			v := authoring.ContentVersion{ID: uuid.New(), TenantID: id.TenantID, ObjectKey: "tenants/t/content/v", ContentHash: hex.EncodeToString(sum[:]),
				FileName: &name, MediaType: &media, SizeBytes: &size, ScanState: tc.state, WrappedDataKey: &wrapped, BoundVersionID: &bound,
				ObjectVersionID: &objectVersion}
			a := sealing.Artifact{ID: uuid.New(), TenantID: id.TenantID, DeliverableID: uuid.New(), State: sealing.ArtifactRendered,
				RenderingTemplate: sealing.TemplateNativeFile, RenderedObjectKey: v.ObjectKey, RenderedHash: v.ContentHash, SourceVersions: []uuid.UUID{v.ID}}
			if tc.sealed {
				key := "tenants/t/artifacts/a/sealed.pdf"
				a.State, a.SealedObjectKey = sealing.ArtifactSealed, &key
			}
			store := sealingmocks.NewMockArtifactStore(ctrl)
			store.EXPECT().Artifact(gomock.Any(), id.TenantID, a.ID).Return(a, nil)
			handoff := authoringmocks.NewMockApprovalHandoff(ctrl)
			handoff.EXPECT().Deliverable(gomock.Any(), id.TenantID, tender, a.DeliverableID).Return(authoring.Deliverable{ID: a.DeliverableID}, nil)
			handoff.EXPECT().ContentVersions(gomock.Any(), id.TenantID, a.SourceVersions).Return(map[uuid.UUID]authoring.ContentVersion{v.ID: v}, nil)
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, TenantID: id.TenantID}, nil)
			objects, keys := mocks.NewMockObjectStore(ctrl), mocks.NewMockKeyService(ctrl)
			var none errcode.Code
			if tc.want == none {
				keys.EXPECT().UnwrapDataKey(gomock.Any(), id.TenantID, "content_version", bound, wrapped).Return(source.Unwrap(bound, sealing1.Wrapped()), nil)
				objects.EXPECT().Get(gomock.Any(), v.ObjectKey, objectVersion).Return(io.NopCloser(bytes.NewReader(object)), nil)
			}
			svc := svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: tenders, Store: store, Handoff: handoff, Objects: objects, Keys: keys})

			got, err := svc.Content(context.Background(), id, tender, a.ID)

			if tc.want != none {
				requireCode(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			body, err := io.ReadAll(got.Body)
			require.NoError(t, err)
			require.NoError(t, got.Body.Close())
			assert.Equal(t, plain, body)
			assert.Equal(t, media, got.MediaType)
			assert.Equal(t, name, got.Name)
		})
	}
}

func TestArtifactServiceContent_RenderedObjectThatCannotBeRead_AnswersByTheCause(t *testing.T) {
	cases := []struct {
		name string
		body io.ReadCloser
		err  error
		want errcode.Code
	}{
		{name: "the object is missing", err: port.ErrObjectMissing, want: errcode.ArtifactNotFound},
		{name: "the store does not answer", err: errors.New("store down"), want: errcode.ObjectStoreUnavailable},
		{name: "the body breaks off", body: io.NopCloser(iotest.ErrReader(errors.New("connection reset"))), want: errcode.ObjectStoreUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
			tender := uuid.New()
			a := sealing.Artifact{ID: uuid.New(), TenantID: id.TenantID, DeliverableID: uuid.New(), State: sealing.ArtifactRendered,
				RenderingTemplate: sealing.TemplatePlain, RenderedObjectKey: "tenants/t/artifacts/a/rendered"}
			store := sealingmocks.NewMockArtifactStore(ctrl)
			store.EXPECT().Artifact(gomock.Any(), id.TenantID, a.ID).Return(a, nil)
			handoff := authoringmocks.NewMockApprovalHandoff(ctrl)
			handoff.EXPECT().Deliverable(gomock.Any(), id.TenantID, tender, a.DeliverableID).Return(authoring.Deliverable{ID: a.DeliverableID}, nil)
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, TenantID: id.TenantID}, nil)
			objects := mocks.NewMockObjectStore(ctrl)
			objects.EXPECT().Get(gomock.Any(), a.RenderedObjectKey, "").Return(tc.body, tc.err)
			svc := svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: tenders, Store: store, Handoff: handoff, Objects: objects})

			_, err := svc.Content(context.Background(), id, tender, a.ID)

			requireCode(t, err, tc.want)
		})
	}
}
