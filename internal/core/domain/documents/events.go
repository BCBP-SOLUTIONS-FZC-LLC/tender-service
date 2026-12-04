package documents

// Event types this module enqueues, as api/asyncapi.yaml names them (§6.2).
const (
	EventKeyInformationExtracted   = "TenderKeyInformationExtracted"
	EventKeyInformationReExtracted = "TenderKeyInformationReExtracted"
	EventDocumentIndexed           = "TenderDocumentIndexed"
	EventDocumentClassified        = "TenderDocumentClassified"
	EventAddendumReceived          = "TenderAddendumReceived"
	EventDocumentDeleted           = "TenderDocumentDeleted"
	EventDocumentPurged            = "TenderDocumentPurged"
	EventDocumentQuarantined       = "TenderDocumentQuarantined"
	EventDocumentRestored          = "TenderDocumentRestored"
	EventDocumentRoleCorrected     = "TenderDocumentRoleCorrected"
	EventDocumentVersionReceived   = "TenderDocumentVersionReceived"
)

// Events lists the event types above, for the check against the AsyncAPI file.
var Events = []string{
	EventKeyInformationExtracted,
	EventKeyInformationReExtracted,
	EventDocumentIndexed,
	EventDocumentClassified,
	EventAddendumReceived,
	EventDocumentDeleted,
	EventDocumentPurged,
	EventDocumentQuarantined,
	EventDocumentRestored,
	EventDocumentRoleCorrected,
	EventDocumentVersionReceived,
}
