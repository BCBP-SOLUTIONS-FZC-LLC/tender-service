package documents

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
)

func TestVersion_OptionalColumns_MapNilWhenNullAndValueWhenSet(t *testing.T) {
	t.Parallel()
	conf := "0.75"
	numeric, err := postgres.Numeric(&conf)
	require.NoError(t, err)

	cases := []struct {
		name string
		row  sqlcgen.DocumentVersion
		set  bool
	}{
		{name: "every optional column null"},
		{name: "empty addendum reasons stay nil", row: sqlcgen.DocumentVersion{AddendumReasons: []string{}}},
		{name: "every optional column set", set: true, row: sqlcgen.DocumentVersion{
			EncryptionNextPart: pgtype.Int4{Int32: 3, Valid: true},
			DataKeyVersion:     pgtype.Int4{Int32: 2, Valid: true},
			RoleConfidence:     numeric,
			AddendumReasons:    []string{"scope"},
			AddendumMaterial:   pgtype.Bool{Bool: true, Valid: true},
			DeletedReason:      sqlcgen.NullDocumentDeletedReason{DocumentDeletedReason: sqlcgen.DocumentDeletedReasonMoved, Valid: true},
			ArchiveExpansion:   sqlcgen.NullArchiveExpansionState{ArchiveExpansionState: sqlcgen.ArchiveExpansionStateDone, Valid: true},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := version(tc.row)
			if !tc.set {
				assert.Nil(t, v.NextPart)
				assert.Nil(t, v.DataKeyVersion)
				assert.Zero(t, v.RoleConfidence)
				assert.Nil(t, v.AddendumReasons)
				assert.Nil(t, v.AddendumMaterial)
				assert.Nil(t, v.DeletedReason)
				assert.Nil(t, v.ArchiveExpansion)
				return
			}
			require.NotNil(t, v.NextPart)
			assert.Equal(t, 3, *v.NextPart)
			require.NotNil(t, v.DataKeyVersion)
			assert.Equal(t, 2, *v.DataKeyVersion)
			assert.InDelta(t, 0.75, v.RoleConfidence, 1e-9)
			assert.Equal(t, []string{"scope"}, v.AddendumReasons)
			require.NotNil(t, v.AddendumMaterial)
			assert.True(t, *v.AddendumMaterial)
			require.NotNil(t, v.DeletedReason)
			assert.Equal(t, "moved", *v.DeletedReason)
			require.NotNil(t, v.ArchiveExpansion)
			assert.Equal(t, "done", *v.ArchiveExpansion)
		})
	}
}
