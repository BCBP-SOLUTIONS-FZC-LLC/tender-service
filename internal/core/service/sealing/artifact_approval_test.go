package sealing

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

func TestNativeWrapperCarriesTheFileAsAnAttachment(t *testing.T) {
	pdf, err := NativeWrapper("bill-of-quantities.xlsx", "ab12", []byte("native file bytes"))
	require.NoError(t, err)
	assert.Equal(t, "%PDF", string(pdf[:4]))
	assert.Contains(t, string(pdf), "EmbeddedFile", "the file rides in the PDF as an embedded attachment (§7.4.13 step 13)")
	assert.Contains(t, string(pdf), "native file bytes", "the bytes of the file are inside")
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
