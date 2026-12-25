package authoring

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// A file version rebuilt from its entry needs its size, which the row requires beside the file name (LLD §3.5).
func TestSubmittedFacts_AFileVersion_IsRebuiltWithItsSize(t *testing.T) {
	name, media, size := "boq.xlsx", "application/pdf", int64(42)
	v := ContentVersion{
		ID: uuid.New(), TenantID: uuid.New(), SectionID: uuid.New(), VersionNo: 2, ObjectKey: "k", ContentHash: "h",
		AuthorID: uuid.New(), FileName: &name, MediaType: &media, SizeBytes: &size, CreatedAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	facts := SubmittedFacts(v, Section{}, nil)
	_, err := evidence.Canonical(facts["size_bytes"])
	require.NoError(t, err, "the entry's hash reads a plain number")
	payload, err := json.Marshal(facts)
	require.NoError(t, err)
	got, err := ContentOf(payload)

	require.NoError(t, err)
	require.NotNil(t, got.SizeBytes)
	assert.Equal(t, size, *got.SizeBytes)
	assert.True(t, SameContent(v, got))
	other := int64(43)
	got.SizeBytes = &other
	assert.False(t, SameContent(v, got), "a row of another size differs from its entry")
}
