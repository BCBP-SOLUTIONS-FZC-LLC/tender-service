package lifecycle

import (
	"errors"
	"slices"

	"github.com/google/uuid"
)

var ErrShareLimit = errors.New("a Tender holds at most 64 shared departments")

const (
	RelationWorking = "working"
	RelationShared  = "shared"
)

type Department struct {
	ID       uuid.UUID
	Name     *string
	Relation string
}

// Departments lists the working departments, then the shared ones that are not
// also working (§7.1.28 step 7).
func Departments(working, shared []uuid.UUID) []Department {
	out := make([]Department, 0, len(working)+len(shared))
	for _, id := range working {
		out = append(out, Department{ID: id, Relation: RelationWorking})
	}
	for _, id := range shared {
		if !slices.Contains(working, id) {
			out = append(out, Department{ID: id, Relation: RelationShared})
		}
	}
	return out
}

// DepartmentsEvent is the TenderDepartmentsChanged payload (§6.2.1.11). A
// restricted Tender carries its working departments only.
func DepartmentsEvent(t Tender, working []uuid.UUID, chainSeq int64) map[string]any {
	shared := t.SharedDepartmentIDs
	if t.Restricted {
		shared = nil
	}
	list := Departments(working, shared)
	items := make([]map[string]any, len(list))
	for i, d := range list {
		items[i] = map[string]any{"department_id": d.ID, "relation": d.Relation}
	}
	return map[string]any{
		"tender_id": t.ID, "version": t.DepartmentsVersion, "departments": items, "restricted": t.Restricted, "chain_seq": chainSeq,
	}
}
