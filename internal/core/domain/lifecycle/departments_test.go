package lifecycle

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestDepartments(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	got := Departments([]uuid.UUID{a, b}, []uuid.UUID{b, c})
	assert.Equal(t, []Department{{ID: a, Relation: RelationWorking}, {ID: b, Relation: RelationWorking}, {ID: c, Relation: RelationShared}}, got,
		"a department both working and shared is listed once, as working")
}

func TestDepartmentsEvent(t *testing.T) {
	work, share := uuid.New(), uuid.New()
	tender := Tender{ID: uuid.New(), DepartmentsVersion: 4, SharedDepartmentIDs: []uuid.UUID{share}}
	ev := DepartmentsEvent(tender, []uuid.UUID{work}, 9)
	assert.Len(t, ev["departments"], 2)
	assert.Equal(t, int64(4), ev["version"])
	assert.Equal(t, int64(9), ev["chain_seq"])

	tender.Restricted = true
	ev = DepartmentsEvent(tender, []uuid.UUID{work}, 9)
	assert.Equal(t, []map[string]any{{"department_id": work, "relation": RelationWorking}}, ev["departments"],
		"a restricted Tender carries working departments only")
}
