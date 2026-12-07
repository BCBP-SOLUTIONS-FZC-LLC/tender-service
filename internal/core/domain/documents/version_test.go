package documents

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestKeyRowID(t *testing.T) {
	tenant, tender, id, original := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	own := ObjectKey(tenant, tender, id)
	tests := []struct {
		name string
		v    Version
		want uuid.UUID
	}{
		{"an original uses its own row", Version{ID: id, TenantID: tenant, TenderID: &tender, ObjectKey: own}, id},
		{"a duplicate uses its original's row", Version{ID: id, TenantID: tenant, TenderID: &tender, DuplicateOfID: &original, ObjectKey: ObjectKey(tenant, tender, original)}, original},
		{"a restored duplicate with its own object uses its own row", Version{ID: id, TenantID: tenant, TenderID: &tender, DuplicateOfID: &original, ObjectKey: own}, id},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, tc.v.KeyRowID()) })
	}
}
