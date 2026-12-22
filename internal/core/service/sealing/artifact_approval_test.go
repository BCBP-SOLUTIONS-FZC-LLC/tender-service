package sealing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestNativeWrapperCarriesTheFileAsAnAttachment(t *testing.T) {
	pdf, err := NativeWrapper("bill-of-quantities.xlsx", "ab12", []byte("native file bytes"))
	require.NoError(t, err)
	assert.Equal(t, "%PDF", string(pdf[:4]))
	assert.Contains(t, string(pdf), "EmbeddedFile", "the file rides in the PDF as an embedded attachment (§7.4.13 step 13)")
	assert.Contains(t, string(pdf), "native file bytes", "the bytes of the file are inside")
}

func TestNativeWrapperTakesAnyFileName(t *testing.T) {
	for _, name := range []string{"جدول الكميات.xlsx", "合同 \U0001F600.docx", "line\x0bbreak.pdf"} {
		pdf, err := NativeWrapper(name, "ab12", []byte("native file bytes"))
		require.NoError(t, err, name)
		assert.Contains(t, string(pdf), "native file bytes")
	}
}

func TestCitedByListsEachDocumentVersionOnce(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	got := citedBy(map[uuid.UUID]authoring.ContentVersion{
		uuid.New(): {CitedDocumentVersions: []uuid.UUID{a, b}},
		uuid.New(): {CitedDocumentVersions: []uuid.UUID{b}},
		uuid.New(): {},
	})
	assert.ElementsMatch(t, []uuid.UUID{a, b}, got)
	assert.Empty(t, citedBy(nil))
}

func TestReusedSealReadsTheEarlierAttemptsFacts(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 123, time.UTC)
	auth := at.Add(-time.Minute)
	meta := map[string]string{
		metaSealedHash: "abc", metaSignature: "sig", metaEmbeddedHash: "file", metaKeyVersion: "4",
		metaSealedAt: at.Format(time.RFC3339Nano), metaAuthTime: auth.Format(time.RFC3339Nano),
	}
	got, err := reused(sealing.ArtifactSeal{AuthTime: time.Unix(1, 0)}, meta)
	require.NoError(t, err)
	assert.Equal(t, "abc", got.Hash)
	assert.Equal(t, "sig", got.SignatureImageHash)
	assert.Equal(t, "file", *got.EmbeddedFileHash)
	assert.Equal(t, 4, got.KeyVersion)
	assert.True(t, got.SealedAt.Equal(at))
	assert.True(t, got.AuthTime.Equal(auth))

	delete(meta, metaEmbeddedHash)
	delete(meta, metaAuthTime)
	bare, err := reused(sealing.ArtifactSeal{AuthTime: auth}, meta)
	require.NoError(t, err)
	assert.Nil(t, bare.EmbeddedFileHash)
	assert.True(t, bare.AuthTime.Equal(auth), "an object without the time keeps the request's")
	assert.Equal(t, "platform", bare.TSAProfile, "an object that names no timestamp profile was stamped by the platform's")

	meta[metaTSAProfile] = "qualified"
	named, err := reused(sealing.ArtifactSeal{}, meta)
	require.NoError(t, err)
	assert.Equal(t, "qualified", named.TSAProfile)
}

func TestReusedSeal_MetadataMissingOrCorruptFact_RefusesWithInternalError(t *testing.T) {
	t.Parallel()
	good := func() map[string]string {
		return map[string]string{metaSealedHash: "abc", metaKeyVersion: "4", metaSealedAt: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)}
	}
	cases := []struct {
		name   string
		mutate func(m map[string]string)
	}{
		{"no key version", func(m map[string]string) { delete(m, metaKeyVersion) }},
		{"an unparsable key version", func(m map[string]string) { m[metaKeyVersion] = "four" }},
		{"no seal time", func(m map[string]string) { delete(m, metaSealedAt) }},
		{"an unparsable seal time", func(m map[string]string) { m[metaSealedAt] = "yesterday" }},
		{"no sealed hash", func(m map[string]string) { delete(m, metaSealedHash) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			meta := good()
			tc.mutate(meta)

			_, err := reused(sealing.ArtifactSeal{}, meta)

			assert.ErrorIs(t, err, errcode.New(errcode.InternalError, ""))
		})
	}
}

func TestDepartmentListIsSorted(t *testing.T) {
	a, b := uuid.MustParse("00000000-0000-0000-0000-00000000000a"), uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	got := departmentList(identity.Identity{Departments: map[uuid.UUID]identity.Level{b: identity.LevelReviewer, a: identity.LevelApprover}})
	assert.Equal(t, a.String()+":approver,"+b.String()+":reviewer", got)
}

func TestAdvanceReadsBackUntilTheEngineAppliesTheApproval(t *testing.T) {
	ctrl := gomock.NewController(t)
	steps := lifecyclemocks.NewMockStepActions(ctrl)
	var waits []time.Duration
	runner := write.NewRunner(portmocks.NewMockTransactor(ctrl), portmocks.NewMockIdempotencyStore(ctrl)).WithWaiter(
		func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil })
	svc := NewArtifactService(ArtifactDeps{Steps: steps, Writes: runner})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	r := ready{step: portlc.Step{ID: uuid.New()}, artifact: sealing.Artifact{ID: uuid.New()}}
	done := time.Now()
	held := []portlc.Assignment{{UserID: id.UserID, Active: true}}
	steps.EXPECT().CompleteTask(gomock.Any(), id, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	gomock.InOrder(
		steps.EXPECT().Task(gomock.Any(), id, r.step.ID).Return(portlc.Task{Status: "READY", Assignments: held}, nil),
		steps.EXPECT().Task(gomock.Any(), id, r.step.ID).Return(portlc.Task{Status: "COMPLETED", Assignments: []portlc.Assignment{{UserID: id.UserID, CompletedAt: &done}}}, nil),
	)

	attached, err := svc.advance(context.Background(), id, r, "")

	require.NoError(t, err)
	assert.True(t, attached, "the approval attaches once the engine has applied the completion (§7.4.13 step 16)")
	assert.Equal(t, []time.Duration{50 * time.Millisecond}, waits)
}

func TestAdvanceOfATaskStillOpenAtTheBoundAnswersEngineUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	steps := lifecyclemocks.NewMockStepActions(ctrl)
	runner := write.NewRunner(portmocks.NewMockTransactor(ctrl), portmocks.NewMockIdempotencyStore(ctrl)).WithWaiter(
		func(context.Context, time.Duration) error { return nil })
	svc := NewArtifactService(ArtifactDeps{Steps: steps, Writes: runner})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	r := ready{step: portlc.Step{ID: uuid.New()}}
	steps.EXPECT().CompleteTask(gomock.Any(), id, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	steps.EXPECT().Task(gomock.Any(), id, r.step.ID).Return(portlc.Task{Status: "READY", Assignments: []portlc.Assignment{{UserID: id.UserID, Active: true}}}, nil).AnyTimes()

	attached, err := svc.advance(context.Background(), id, r, "")

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.WorkflowEngineUnavailable, e.Code)
	assert.False(t, attached)
}
