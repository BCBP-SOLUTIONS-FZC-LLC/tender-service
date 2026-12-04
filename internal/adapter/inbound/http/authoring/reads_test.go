package authoring

import (
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestReadRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables"
	sec := "/tenders/{tender_id}/sections/{section_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, d, false, false),
		family(http.MethodGet, d+"/{deliverable_id}", false, false),
		family(http.MethodGet, d+"/{deliverable_id}/sections", false, false),
		family(http.MethodGet, sec, false, false),
		family(http.MethodGet, sec+"/versions", false, false),
		family(http.MethodGet, sec+"/versions/{version_id}", false, false),
		[]refusal{
			invalid("a Deliverable list in no state", http.MethodGet, d, "?state=ajar", "", "state"),
			invalid("a Deliverable list with a Stage that is no id", http.MethodGet, d, "?stage_id=x", "", "stage_id"),
			invalid("a Deliverable list with a limit out of range", http.MethodGet, d, "?limit=101", "", "limit"),
			badCursor(d),
			invalid("a Section list with a limit out of range", http.MethodGet, d+"/{deliverable_id}/sections", "?limit=0", "", "limit"),
			badCursor(d + "/{deliverable_id}/sections"),
			invalid("a version list with a limit out of range", http.MethodGet, sec+"/versions", "?limit=0", "", "limit"),
			badCursor(sec + "/versions"),
			invalid("a work list for no step", http.MethodGet, "/deliverable-work-items", "?step=audit", "", "step"),
			badCursor("/deliverable-work-items"),
		},
	))
}

func TestStepNamesAndEmptyIDLists(t *testing.T) {
	assert.Equal(t, "", stepName(0), "a tier no step names has no name")
	assert.Equal(t, []uuid.UUID{}, nonNil(nil), "a list with no ids answers an empty list, not null")
	id := uuid.New()
	assert.Equal(t, []uuid.UUID{id}, nonNil([]uuid.UUID{id}))
}
