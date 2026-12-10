package authoring

// Event types this module enqueues, as api/asyncapi.yaml names them (§6.2.3).
const (
	EventSectionSubmitted      = "TenderSectionSubmitted"
	EventSectionReviewed       = "TenderSectionReviewed"
	EventSectionReturned       = "TenderSectionReturned"
	EventSectionSourceRemoved  = "TenderSectionSourceRemoved"
	EventDeliverableAbandoned  = "TenderDeliverableAbandoned"
	EventDeliverableChanged    = "TenderDeliverableChanged"
	EventGapRaised             = "TenderGapRaised"
	EventGapResolved           = "TenderGapResolved"
	EventGapAccepted           = "TenderGapAccepted"
	EventClarificationIssued   = "TenderClarificationIssued"
	EventClarificationAnswered = "TenderClarificationAnswered"
)

// Events lists the event types above, for the check against the AsyncAPI file.
var Events = []string{
	EventSectionSubmitted,
	EventSectionReviewed,
	EventSectionReturned,
	EventSectionSourceRemoved,
	EventDeliverableAbandoned,
	EventDeliverableChanged,
	EventGapRaised,
	EventGapResolved,
	EventGapAccepted,
	EventClarificationIssued,
	EventClarificationAnswered,
}
