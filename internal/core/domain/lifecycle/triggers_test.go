package lifecycle

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestStageTriggerEnvelopeIDFollowsTheTenderTheStageTypeAndTheFact(t *testing.T) {
	tender, fact := uuid.New(), uuid.New()
	id := StageTriggerEnvelopeID(tender, "bid_no_bid", fact)
	assert.Equal(t, id, StageTriggerEnvelopeID(tender, "bid_no_bid", fact), "a repeated check derives the same id")
	assert.NotEqual(t, id, StageTriggerEnvelopeID(uuid.New(), "bid_no_bid", fact))
	assert.NotEqual(t, id, StageTriggerEnvelopeID(tender, "bid_preparation", fact))
	assert.NotEqual(t, id, StageTriggerEnvelopeID(tender, "bid_no_bid", uuid.New()))
}

func TestOnlyALiveTenderTakesAStageTriggerNotice(t *testing.T) {
	for state, want := range map[State]bool{
		StateReceived: false, StateOnHold: false, StateRejected: false, StateDeclined: false, StateContracted: false,
		StateLost: false, StateLapsed: false, StateWithdrawn: false,
		StateAssessing: true, StateActive: true, StateSubmitted: true, StateWon: true,
	} {
		assert.Equal(t, want, state.TakesStageTriggerNotice(), string(state))
	}
}

func TestStageTriggerPayloadNamesTheFact(t *testing.T) {
	tender, fact := uuid.New(), uuid.New()
	assert.Equal(t, map[string]any{"tender_id": tender, "stage_type": "bid_no_bid", "trigger_kind": "document_role", "fact_id": fact},
		StageTriggerPayload(tender, "bid_no_bid", "document_role", fact))
}
