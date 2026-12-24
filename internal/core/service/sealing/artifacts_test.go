package sealing_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

func TestPlainRendersAPDF(t *testing.T) {
	pdf, err := svcseal.Plain(portauth.RenderSource{Title: "Technical offer", Sections: []portauth.RenderSection{
		{Title: "Scope", Text: "Design and build of the bridge — façade included."},
		{Title: "Method", Text: "Phased works."},
	}})
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(pdf, []byte("%PDF-")), "the built-in plain template renders PDF in process (§7.4.10 step 4)")
}

func TestPlainRefusesACharacterTheFontCannotShow(t *testing.T) {
	cases := []struct {
		name   string
		src    portauth.RenderSource
		detail []string
	}{
		{"Chinese text in a Section", portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{
			{Title: "Scope", Text: "Bridge works."}, {Title: "Terms", Text: "Payment 合同 within 30 days"}}}, []string{"Terms", "U+5408"}},
		{"Chinese in a Section title", portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{{Title: "合同", Text: "Bridge works."}}}, []string{"U+5408"}},
		{"Chinese in the Deliverable title", portauth.RenderSource{Title: "合同", Sections: []portauth.RenderSection{{Title: "Scope", Text: "Bridge works."}}}, []string{"Deliverable title", "U+5408"}},
		{"a character outside the basic plane", portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{{Title: "Scope", Text: "Done \U0001F600"}}}, []string{"Scope", "U+1F600"}},
		{"a control character", portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{{Title: "Scope", Text: "line\x0bbreak"}}}, []string{"Scope", "U+000B"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pdf, err := svcseal.Plain(tc.src)

			e, ok := errcode.As(err)
			require.True(t, ok, "want a coded error, got %v", err)
			assert.Equal(t, errcode.ArtifactCharacterUnsupported, e.Code)
			for _, want := range tc.detail {
				assert.Contains(t, e.Detail, want)
			}
			assert.Nil(t, pdf)
		})
	}
}

func TestPlainNamesTheFirstUnsupportedCharacterOnly(t *testing.T) {
	_, err := svcseal.Plain(portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{{Title: "Scope", Text: "ok 合同 then \U0001F600"}}})

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Contains(t, e.Detail, "U+5408")
	assert.NotContains(t, e.Detail, "U+1F600")
}

func TestPlainRendersArabicAndMixedText(t *testing.T) {
	pdf, err := svcseal.Plain(portauth.RenderSource{Title: "العرض الفني", Sections: []portauth.RenderSection{
		{Title: "Terms / الشروط", Text: "Payment to شركة البناء within 30 days.\nيدفع المبلغ 1,250 درهم خلال 30 يوماً."}}})
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(pdf, []byte("%PDF-")))
}

func TestPlainShowsEveryLatinCodePageCharacter(t *testing.T) {
	pdf, err := svcseal.Plain(portauth.RenderSource{Title: "Prix € ‘offre’", Sections: []portauth.RenderSection{
		{Title: "Étendue", Text: "Façade — ñ ü ß “quoted” …\r\n\tindented"}}})
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(pdf, []byte("%PDF-")))
}

func TestRenderOfTextTheFontCannotShowStoresNothing(t *testing.T) {
	r := newArtifactRig(t) // no expectation on the store, the objects, the encrypter or the evidence log: calling any fails the test
	src := portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{{Title: "Terms", Text: "合同"}}, Versions: []uuid.UUID{uuid.New()}}

	_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), src)

	e, ok := errcode.As(err)
	require.True(t, ok, "want a coded error, got %v", err)
	assert.Equal(t, errcode.ArtifactCharacterUnsupported, e.Code, "the render refuses with its own code, not RENDER_UNAVAILABLE")
	assert.Contains(t, e.Detail, "Terms")
	assert.Contains(t, e.Detail, "U+5408")
}

type artifactRig struct {
	svc     *svcseal.Artifacts
	store   *sealingmocks.MockArtifactStore
	objects *mocks.MockObjectStore
	crypto  *mocks.MockEncrypter
	log     *mocks.MockEvidenceLog
	tenant  uuid.UUID
}

func newArtifactRig(t *testing.T) *artifactRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &artifactRig{store: sealingmocks.NewMockArtifactStore(ctrl), objects: mocks.NewMockObjectStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl),
		log: mocks.NewMockEvidenceLog(ctrl), tenant: uuid.New()}
	r.svc = svcseal.NewArtifacts(r.store, r.objects, r.crypto, r.log)
	return r
}

var plainSource = portauth.RenderSource{Title: "Offer", Sections: []portauth.RenderSection{{Title: "Scope", Text: "Bridge works."}}, Versions: []uuid.UUID{uuid.New()}}

func TestRenderOfANativeFileStoresNothing(t *testing.T) {
	r := newArtifactRig(t) // no expectation on any port: the artifact is the file version itself
	file := authoring.ContentVersion{ID: uuid.New(), ObjectKey: "tenants/t/native/bond.docx", ContentHash: "file-hash"}

	got, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), portauth.RenderSource{File: &file})
	require.NoError(t, err)
	assert.Equal(t, file.ObjectKey, got.ObjectKey)
	assert.Equal(t, "file-hash", got.Hash)
	assert.Equal(t, sealing.TemplateNativeFile, got.Template)
	assert.Equal(t, []uuid.UUID{file.ID}, got.Versions)
}

func TestRenderStopsAtTheFirstFailedStep(t *testing.T) {
	down := errors.New("object store down")
	steps := []struct {
		name  string
		setup func(r *artifactRig)
		want  func(t *testing.T, err error)
	}{
		{"the text cannot be encrypted", func(r *artifactRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), r.tenant, "artifact", gomock.Any(), gomock.Any()).Return("", down)
		}, func(t *testing.T, err error) { assert.ErrorIs(t, err, down) }},
		{"the upload cannot start", func(r *artifactRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
			r.objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Nil()).Return("", down)
		}, nil},
		{"the part cannot be uploaded", func(r *artifactRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
			r.objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Nil()).Return("up-1", nil)
			r.objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), "up-1", int32(1), []byte("vault:v1:x")).Return(down)
		}, nil},
		{"the upload cannot complete", func(r *artifactRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
			r.objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Nil()).Return("up-1", nil)
			r.objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), "up-1", int32(1), gomock.Any()).Return(nil)
			r.objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), "up-1").Return("", down)
		}, nil},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			r := newArtifactRig(t)
			s.setup(r)
			_, err := r.svc.Render(context.Background(), r.tenant, uuid.New(), plainSource)
			if s.want != nil {
				s.want(t, err)
				return
			}
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code, "an object-store failure answers OBJECT_STORE_UNAVAILABLE (§7.4.10 step 5)")
			assert.ErrorIs(t, err, down)
		})
	}
}

func TestRecordAndVoidReturnTheStoreFailure(t *testing.T) {
	down := errors.New("database down")
	tender, deliverable := uuid.New(), uuid.New()
	actor := evidence.Actor{Kind: evidence.ActorSystem, SubjectID: uuid.New()}

	r := newArtifactRig(t)
	r.store.EXPECT().VoidRendered(gomock.Any(), r.tenant, deliverable).Return(sealing.Artifact{}, down)
	_, err := r.svc.Record(context.Background(), r.tenant, tender, deliverable, portauth.Rendered{ID: uuid.New()}, actor, "trace")
	assert.ErrorIs(t, err, down, "a failed void stops the record before the insert")

	r = newArtifactRig(t)
	r.store.EXPECT().VoidRendered(gomock.Any(), r.tenant, deliverable).Return(sealing.Artifact{}, sealing.ErrNotFound)
	r.store.EXPECT().InsertRendered(gomock.Any(), gomock.Any()).Return(sealing.Artifact{}, down)
	_, err = r.svc.Record(context.Background(), r.tenant, tender, deliverable, portauth.Rendered{ID: uuid.New()}, actor, "trace")
	assert.ErrorIs(t, err, down, "with nothing to void, the insert's failure is returned")

	r = newArtifactRig(t)
	r.store.EXPECT().VoidRendered(gomock.Any(), r.tenant, deliverable).Return(sealing.Artifact{ID: uuid.New()}, nil)
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
	voided, err := r.svc.Void(context.Background(), r.tenant, tender, deliverable, "rendered_again", actor, "trace")
	assert.ErrorIs(t, err, down)
	assert.Equal(t, uuid.Nil, voided, "a void whose entry was not written reports nothing voided")
}

func TestLive_ListedDeliverables_AnswersTheRenderedArtifactOfEachByDeliverableId(t *testing.T) {
	t.Parallel()
	r := newArtifactRig(t)
	withArtifact, without := uuid.New(), uuid.New()
	rendered := sealing.Artifact{ID: uuid.New(), DeliverableID: withArtifact, State: sealing.ArtifactRendered, RenderedHash: "abc",
		CreatedAt: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)}
	r.store.EXPECT().RenderedOf(gomock.Any(), r.tenant, []uuid.UUID{withArtifact, without}).Return([]sealing.Artifact{rendered}, nil)

	got, err := r.svc.Live(context.Background(), r.tenant, []uuid.UUID{withArtifact, without})

	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]portauth.ArtifactSummary{withArtifact: {ID: rendered.ID, State: "rendered", RenderedHash: "abc", RenderedAt: rendered.CreatedAt}}, got)
}

func TestLive_StoreFails_ReturnsTheFailure(t *testing.T) {
	t.Parallel()
	r := newArtifactRig(t)
	r.store.EXPECT().RenderedOf(gomock.Any(), r.tenant, gomock.Any()).Return(nil, assert.AnError)

	_, err := r.svc.Live(context.Background(), r.tenant, []uuid.UUID{uuid.New()})

	assert.ErrorIs(t, err, assert.AnError)
}

// §7.4.10 step 7: an approval is under way on a stored sealed object or an unanswered idempotency row.
func TestApprovalUnderWay(t *testing.T) {
	t.Parallel()
	tenant, artifact := uuid.New(), uuid.New()
	for name, c := range map[string]struct {
		head         error
		stored, fail bool
	}{
		"a stored object":     {stored: true},
		"no object":           {head: port.ErrObjectMissing},
		"an unreadable store": {head: assert.AnError, fail: true},
	} {
		sealed := mocks.NewMockSealedObjects(gomock.NewController(t))
		sealed.EXPECT().HeadSealed(gomock.Any(), sealing.SealedKey(tenant, artifact)).Return(port.SealedInfo{}, c.head)

		stored, err := svcseal.NewArtifacts(nil, nil, nil, nil).WithApprovals(sealed, nil).SealStored(context.Background(), tenant, artifact)

		assert.Equal(t, c.stored, stored, name)
		assert.Equal(t, c.fail, err != nil, name)
	}

	ctrl := gomock.NewController(t)
	store, idem := sealingmocks.NewMockArtifactStore(ctrl), mocks.NewMockIdempotencyStore(ctrl)
	svc := svcseal.NewArtifacts(store, nil, nil, nil).WithApprovals(nil, idem)
	store.EXPECT().ArtifactForUpdate(gomock.Any(), tenant, artifact).Return(sealing.Artifact{}, nil)
	idem.EXPECT().PendingFor(gomock.Any(), tenant, "artifact_approval", artifact).Return(true, nil)

	pending, err := svc.ApprovalPending(context.Background(), tenant, artifact)

	require.NoError(t, err)
	assert.True(t, pending)

	store.EXPECT().ArtifactForUpdate(gomock.Any(), tenant, artifact).Return(sealing.Artifact{}, assert.AnError)
	_, err = svc.ApprovalPending(context.Background(), tenant, artifact)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestLive_NoDeliverables_ReadsNothing(t *testing.T) {
	t.Parallel()
	r := newArtifactRig(t)

	got, err := r.svc.Live(context.Background(), r.tenant, nil)

	require.NoError(t, err)
	assert.Empty(t, got)
}
