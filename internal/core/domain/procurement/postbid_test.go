package procurement

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func ref() *uuid.UUID { id := uuid.New(); return &id }

func day() *string { s := "2026-12-01"; return &s }

func fieldsOf(i PostBidItem) []string {
	var out []string
	for _, f := range i.Shape() {
		out = append(out, f.Field)
	}
	return out
}

func TestPostBidKindsAreTheSix(t *testing.T) {
	for _, k := range []PostBidKind{PostBidGrading, PostBidQuery, PostBidAnswer, PostBidMeeting, PostBidConcession, PostBidKind("condition")} {
		assert.True(t, k.Valid(), k)
	}
	assert.False(t, PostBidKind("note").Valid())
	assert.False(t, PostBidKind("").Valid())
}

func TestPostBidShape(t *testing.T) {
	cases := []struct {
		name string
		item PostBidItem
		want []string
	}{
		{"an answer names its parent", PostBidItem{Kind: PostBidAnswer, ParentItemID: ref()}, nil},
		{"an answer without a parent", PostBidItem{Kind: PostBidAnswer}, []string{"parent_item_id"}},
		{"a concession names a submission", PostBidItem{Kind: PostBidConcession, SubmissionID: ref()}, nil},
		{"a concession without a submission", PostBidItem{Kind: PostBidConcession}, []string{"submission_id"}},
		{"a meeting names its date", PostBidItem{Kind: PostBidMeeting, OccurredOn: day()}, nil},
		{"a meeting without a date", PostBidItem{Kind: PostBidMeeting}, []string{"occurred_on"}},
		{"a grading may name a submission", PostBidItem{Kind: PostBidGrading, SubmissionID: ref()}, nil},
		{"a query alone", PostBidItem{Kind: PostBidQuery}, nil},
		{"a follow-up query names the item it continues", PostBidItem{Kind: PostBidQuery, ParentItemID: ref()}, nil},
		{"a grading with a date", PostBidItem{Kind: PostBidGrading, OccurredOn: day()}, []string{"occurred_on"}},
		{"a meeting with a malformed date", PostBidItem{Kind: PostBidMeeting, OccurredOn: ptr("1 Dec")}, []string{"occurred_on"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, fieldsOf(c.item))
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestPostBidApplyKeepsTheKindAndWhatThePatchLeavesOut(t *testing.T) {
	parent, sub := ref(), ref()
	cur := PostBidItem{ID: uuid.New(), Kind: PostBidAnswer, Text: "old", ParentItemID: parent, SubmissionID: sub}
	got := cur.Apply(PostBidPatch{Text: ptr("new")})
	assert.Equal(t, "new", got.Text)
	assert.Equal(t, PostBidAnswer, got.Kind)
	assert.Equal(t, parent, got.ParentItemID)
	assert.Equal(t, sub, got.SubmissionID)
	other := ref()
	got = cur.Apply(PostBidPatch{ParentItemID: other, OccurredOn: day()})
	assert.Equal(t, "old", got.Text)
	assert.Equal(t, other, got.ParentItemID)
	assert.Equal(t, day(), got.OccurredOn)
	assert.Equal(t, "old", cur.Text, "the item is not changed in place")
}

func TestPostBidChanged(t *testing.T) {
	parent := ref()
	cur := PostBidItem{Kind: PostBidAnswer, Text: "same", ParentItemID: parent}
	assert.False(t, cur.Changed(PostBidPatch{}))
	assert.False(t, cur.Changed(PostBidPatch{Text: ptr("same"), ParentItemID: ptr(*parent)}))
	assert.True(t, cur.Changed(PostBidPatch{Text: ptr("other")}))
	assert.True(t, cur.Changed(PostBidPatch{ParentItemID: ref()}))
	assert.True(t, cur.Changed(PostBidPatch{SubmissionID: ref()}))
	assert.True(t, cur.Changed(PostBidPatch{OccurredOn: day()}))
}

func TestRecordedFactsHoldTheItemKindAndTextHash(t *testing.T) {
	id := uuid.New()
	assert.Equal(t, map[string]any{"item_id": id, "kind": "query", "text_hash": "abc"}, RecordedFacts(id, PostBidQuery, "abc"))
}
