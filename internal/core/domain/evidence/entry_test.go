package evidence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	goldenTenant = uuid.MustParse("0190a000-0000-7000-8000-000000000001")
	goldenChain  = uuid.MustParse("0190a000-0000-7000-8000-000000000002")
	goldenActor  = uuid.MustParse("0190a000-0000-7000-8000-000000000003")
	goldenGap    = uuid.MustParse("0190a000-0000-7000-8000-000000000004")
)

func goldenDraft() Draft {
	return Draft{
		ID:         uuid.New(),
		TenantID:   goldenTenant,
		ChainKey:   goldenChain,
		OccurredAt: time.Date(2026, 12, 3, 10, 0, 0, 123456789, time.UTC),
		EntryType:  "GapMoved",
		Actor:      Actor{Kind: ActorPerson, SubjectID: goldenActor},
		Payload: map[string]any{
			"gap_id": goldenGap, "from_state": "open", "to_state": "answered",
			"clarification_item_id": (*uuid.UUID)(nil), "actor_id": goldenActor,
		},
		TraceID: "trace-outside-the-hash",
	}
}

func TestGoldenVector(t *testing.T) {
	e, err := Seal(goldenDraft(), Head{LastSeq: 0, LastHash: ZeroHash})
	require.NoError(t, err)
	assert.Equal(t, int64(1), e.Seq)
	assert.Equal(t, ZeroHash, e.PrevHash)
	assert.Equal(t, "c80ed8e566a5a1aea8e4a1bb46a2065571e5073f820d2ca34caa6c0f7551570c", e.Hash)
}

func TestTwoWritersOfOneFactProduceOneHash(t *testing.T) {
	a, err := Seal(goldenDraft(), Head{LastHash: ZeroHash})
	require.NoError(t, err)

	other := goldenDraft()
	other.ID = uuid.New()
	other.TraceID = "another-trace"
	other.Actor.SubAtTime = "kept outside the hash"
	other.Payload = map[string]any{
		"to_state": "answered", "actor_id": goldenActor.String(), "from_state": "open",
		"gap_id": goldenGap.String(), "clarification_item_id": nil,
	}
	b, err := Seal(other, Head{LastHash: ZeroHash})
	require.NoError(t, err)
	assert.Equal(t, a.Hash, b.Hash, "§18.9 rule 2")
}

func TestHashSurvivesAJSONRoundTrip(t *testing.T) {
	d := goldenDraft()
	d.EntryType = "DeliverableMoved"
	d.Payload = map[string]any{
		"deliverable_id": uuid.New(), "from_state": "in_preparation", "to_state": "in_review",
		"cause": "prepare_completed", "section_ids": []uuid.UUID{uuid.New(), uuid.New()},
	}
	e, err := Seal(d, Head{LastSeq: 4, LastHash: "ab"})
	require.NoError(t, err)

	raw, err := json.Marshal(normalise(e.Payload))
	require.NoError(t, err)
	var back map[string]any
	require.NoError(t, json.Unmarshal(raw, &back))
	e.Payload = back
	again, err := e.ComputeHash()
	require.NoError(t, err)
	assert.Equal(t, e.Hash, again, "a payload read back from jsonb verifies")
}

func TestSealChainsAfterTheHead(t *testing.T) {
	first, err := Seal(goldenDraft(), Head{LastHash: ZeroHash})
	require.NoError(t, err)
	second, err := Seal(goldenDraft(), Head{LastSeq: first.Seq, LastHash: first.Hash})
	require.NoError(t, err)
	assert.Equal(t, int64(2), second.Seq)
	assert.Equal(t, first.Hash, second.PrevHash)
	assert.NotEqual(t, first.Hash, second.Hash)

	caused := goldenDraft()
	id := uuid.New()
	caused.CausedBy = &id
	third, err := Seal(caused, Head{LastSeq: first.Seq, LastHash: first.Hash})
	require.NoError(t, err)
	assert.NotEqual(t, second.Hash, third.Hash, "caused_by_entry_id is in the hash input")
}

func TestValidateRefuses(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Draft)
		want   error
	}{
		{name: "unknown entry type", mutate: func(d *Draft) { d.EntryType = "GapInvented" }, want: ErrUnknownEntryType},
		{name: "entry type with no shape yet", mutate: func(d *Draft) { d.EntryType = "RestoreApplied" }, want: ErrShapeUndefined},
		{name: "unknown payload field (§18.9 rule 3)", mutate: func(d *Draft) { d.Payload["note"] = "x" }, want: ErrUnknownField},
		{name: "missing chain key", mutate: func(d *Draft) { d.ChainKey = uuid.Nil }, want: ErrInvalidEntry},
		{name: "missing id", mutate: func(d *Draft) { d.ID = uuid.Nil }, want: ErrInvalidEntry},
		{name: "missing tenant", mutate: func(d *Draft) { d.TenantID = uuid.Nil }, want: ErrInvalidEntry},
		{name: "missing time", mutate: func(d *Draft) { d.OccurredAt = time.Time{} }, want: ErrInvalidEntry},
		{name: "unknown actor kind", mutate: func(d *Draft) { d.Actor.Kind = "robot" }, want: ErrInvalidEntry},
		{name: "text without its hash", mutate: func(d *Draft) { d.Text = &Text{Protected: "c"} }, want: ErrInvalidEntry},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := goldenDraft()
			tt.mutate(&d)
			_, err := Seal(d, Head{LastHash: ZeroHash})
			assert.ErrorIs(t, err, tt.want)
		})
	}
}

func TestRegisterShape(t *testing.T) {
	RegisterShape("TenderPurged", "tender_id")
	RegisterShape("TenderPurged", "tender_id")
	fields, ok := Shape("TenderPurged")
	assert.True(t, ok)
	assert.Equal(t, []string{"tender_id"}, fields)
	assert.Panics(t, func() { RegisterShape("TenderPurged", "tender_id", "extra") }, "two writers must agree")
	assert.Panics(t, func() { RegisterShape("NotAType") })
}

func TestJobActorAndTextHash(t *testing.T) {
	a := JobActor("chain_verification")
	assert.Equal(t, ActorSystem, a.Kind)
	assert.Equal(t, "tender-service/chain_verification", a.SubAtTime)
	assert.Equal(t, "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", HashText("hello"))
}

func TestHashRefusesAFractionalPayload(t *testing.T) {
	_, err := Entry{Draft: Draft{Payload: map[string]any{"x": 1.5}}}.ComputeHash()
	assert.ErrorIs(t, err, ErrNotCanonicalizable)
	assert.Equal(t, int64(3), normalise(int32(3)))
}
