package lifecycle

// Event types this module enqueues, as api/asyncapi.yaml names them (§6.2).
const (
	EventAccepted           = "TenderAccepted"
	EventAccessGranted      = "TenderAccessGranted"
	EventAccessRevoked      = "TenderAccessRevoked"
	EventClassified         = "TenderClassified"
	EventContracted         = "TenderContracted"
	EventDeadlineMoved      = "TenderDeadlineMoved"
	EventDepartmentsChanged = "TenderDepartmentsChanged"
	EventDetailsChanged     = "TenderDetailsChanged"
	EventGrantRequired      = "TenderGrantRequired"
	EventHeld               = "TenderHeld"
	EventLapsed             = "TenderLapsed"
	EventReceived           = "TenderReceived"
	EventRestricted         = "TenderRestricted"
	EventResumed            = "TenderResumed"
	EventStageStartFailed   = "TenderStageStartFailed"
	EventWithdrawn          = "TenderWithdrawn"
)

// Events lists the event types above, for the check against the AsyncAPI file.
var Events = []string{
	EventAccepted,
	EventAccessGranted,
	EventAccessRevoked,
	EventClassified,
	EventContracted,
	EventDeadlineApproaching,
	EventDeadlineMoved,
	EventDepartmentsChanged,
	EventDetailsChanged,
	EventGrantRequired,
	EventHeld,
	EventLapsed,
	EventReceived,
	EventRestricted,
	EventPurged,
	EventResumed,
	EventStageStartFailed,
	EventStageTriggerMet,
	EventTenantExportDownloaded,
	EventTenantExportReady,
	EventTenantKeyDestroyed,
	EventWithdrawn,
}
