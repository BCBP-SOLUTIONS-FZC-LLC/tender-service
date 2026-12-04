package commercial

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestFieldDistinguishesAbsentNullAndValue(t *testing.T) {
	var body struct {
		Key     Field[string]    `json:"key"`
		Package Field[uuid.UUID] `json:"package"`
		Absent  Field[string]    `json:"absent"`
	}
	id := uuid.New()
	require.NoError(t, json.Unmarshal([]byte(`{"key":null,"package":"`+id.String()+`"}`), &body))
	assert.True(t, body.Key.Set)
	assert.Nil(t, body.Key.Value, "an explicit null is set and empty")
	assert.True(t, body.Package.Set)
	assert.Equal(t, id, *body.Package.Value)
	assert.False(t, body.Absent.Set)
	assert.Error(t, json.Unmarshal([]byte(`{"package":"nope"}`), &body))
}

func ptr[T any](v T) *T { return &v }

func TestItemFieldsAgreeWithTheirKind(t *testing.T) {
	clarification := uuid.New()
	tests := []struct {
		name  string
		item  Item
		field string
	}{
		{"a plain matrix item", Item{Statement: StatementComplies}, ""},
		{"a deviation with handling accept", Item{FromContractReview: true, Statement: StatementDeviates, Handling: ptr(HandlingAccept),
			PositionResult: ptr(ResultBeyond)}, ""},
		{"a clarify handling with its item", Item{FromContractReview: true, Statement: StatementClarifies, Handling: ptr(HandlingClarify),
			ClarificationItemID: &clarification}, ""},
		{"a matrix item with a position result", Item{Statement: StatementComplies, PositionResult: ptr(ResultBeyond)}, "position_result"},
		{"a matrix item with a handling", Item{Statement: StatementDeviates, Handling: ptr(HandlingQualify)}, "handling"},
		{"a clarify handling without its item", Item{FromContractReview: true, Statement: StatementClarifies, Handling: ptr(HandlingClarify)},
			"clarification_item_id"},
		{"a clarification item without the clarify handling", Item{FromContractReview: true, Statement: StatementDeviates,
			Handling: ptr(HandlingAccept), ClarificationItemID: &clarification}, "clarification_item_id"},
		{"a clarification item with no handling", Item{Statement: StatementComplies, ClarificationItemID: &clarification}, "clarification_item_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bad := tt.item.Check()
			if tt.field == "" {
				assert.Empty(t, bad)
				return
			}
			require.Len(t, bad, 1)
			assert.Equal(t, tt.field, bad[0].Field)
		})
	}
}

func TestItemIsADeviation(t *testing.T) {
	assert.True(t, Item{FromContractReview: true, Statement: StatementComplies}.Deviation(), "a contract-review item is a deviation")
	assert.True(t, Item{Statement: StatementDeviates}.Deviation(), "an item that states a deviation is one")
	assert.False(t, Item{Statement: StatementClarifies}.Deviation())
}

func TestPatchAppliesOverAnItem(t *testing.T) {
	section, pkg := uuid.New(), uuid.New()
	item := Item{FromContractReview: true, Statement: StatementDeviates, FieldKey: ptr("liability_cap"), SectionID: &section, PackageID: &pkg,
		PositionResult: ptr(ResultBeyond), Handling: ptr(HandlingAccept)}
	var p ItemPatch
	require.NoError(t, json.Unmarshal([]byte(`{"field_key":null,"statement":"complies","handling":"qualify"}`), &p))

	got := p.Apply(item)
	assert.Nil(t, got.FieldKey, "an explicit null clears the field")
	assert.Equal(t, StatementComplies, got.Statement)
	assert.Equal(t, HandlingQualify, *got.Handling)
	assert.Equal(t, section, *got.SectionID, "a field the patch leaves out stays")
	assert.Equal(t, ResultBeyond, *got.PositionResult)
	assert.Equal(t, "liability_cap", *item.FieldKey, "the item it was applied to is unchanged")
	assert.True(t, p.Touches(), "a patch with a field changes the item")
	assert.False(t, ItemPatch{}.Touches())
}

func TestPatchChangesText(t *testing.T) {
	var p ItemPatch
	require.NoError(t, json.Unmarshal([]byte(`{"requirement":"Cap at 100%","company_statement":null}`), &p))
	got := p.ApplyText(Text{Requirement: "Cap at 50%", CompanyStatement: ptr("We comply"), QualificationWording: ptr("None")})
	assert.Equal(t, "Cap at 100%", got.Requirement)
	assert.Nil(t, got.CompanyStatement)
	assert.Equal(t, "None", *got.QualificationWording)
	assert.True(t, p.ChangesText())
	assert.False(t, ItemPatch{}.ChangesText())
}

func TestToggleFactsFitTheirShapes(t *testing.T) {
	item := Item{ID: uuid.New(), TenderID: uuid.New(), FromContractReview: true, Statement: StatementDeviates}
	at := time.Date(2026, 12, 4, 10, 0, 0, 123, time.UTC)
	actor := uuid.New()
	for _, entry := range []string{EntryWithdrawn, EntryRestored} {
		d := evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: item.TenderID, OccurredAt: at, EntryType: entry,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: actor}, Payload: ToggleFacts(item, actor, at)}
		require.NoError(t, evidence.Validate(d), entry)
	}
	facts := ToggleFacts(item, actor, at)
	assert.Equal(t, item.ID, facts["item_id"])
	assert.Equal(t, true, facts["from_contract_review"])
	assert.Equal(t, "deviates", facts["statement"])
	assert.Equal(t, actor, facts["actor_id"])
	assert.Equal(t, "2026-12-04T10:00:00.000000123Z", facts["at"])
}
