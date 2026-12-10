package lifecycle

import "github.com/google/uuid"

// EventStageTriggerMet tells the Tender Admin that a fact meets the trigger of a stage type the Tender holds no Stage of
// (§6.2.1.27).
const EventStageTriggerMet = "TenderStageTriggerMet"

var triggerSpace = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tender-service/stage-trigger"))

// StageTriggerEnvelopeID derives the envelope id of a notice from the Tender, the stage type and the fact, so a repeated
// check enqueues nothing (§7.1.34 rule 4).
func StageTriggerEnvelopeID(tenderID uuid.UUID, stageType string, factID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(triggerSpace, []byte(tenderID.String()+"/"+stageType+"/"+factID.String()))
}

// TakesStageTriggerNotice is false for a Tender that is Received, On hold or closed (§7.1.34 rule 5).
func (s State) TakesStageTriggerNotice() bool {
	return s != StateReceived && s != StateOnHold && !s.Closed()
}

// StageTriggerPayload is the payload of TenderStageTriggerMet.
func StageTriggerPayload(tenderID uuid.UUID, stageType, kind string, factID uuid.UUID) map[string]any {
	return map[string]any{"tender_id": tenderID, "stage_type": stageType, "trigger_kind": kind, "fact_id": factID}
}
