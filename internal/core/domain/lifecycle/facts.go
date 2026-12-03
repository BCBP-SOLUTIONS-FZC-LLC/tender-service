package lifecycle

import (
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// Evidence entry types of the Tender written by this module (§3.9). The
// payload shapes are the service's own until the LLD lists them (TS-Q15).
const (
	EntryTenderRecorded = "TenderRecorded"
	EntryTenderUpdated  = "TenderUpdated"
	EntryTenderMoved    = "TenderMoved"
)

// Causes of TenderMoved.
const (
	CauseAcceptance = "acceptance"
)

func init() {
	evidence.RegisterShape(EntryTenderRecorded, "tender_id", "origin", "title_sha256", "client_id",
		"client_reference_sha256", "reissues_tender_id", "received_at")
	evidence.RegisterShape(EntryTenderUpdated, "tender_id", "fields", "record_version")
	evidence.RegisterShape(EntryTenderMoved, "tender_id", "from_state", "to_state", "cause", "reason_sha256")
}

// RecordedFacts is the payload of TenderRecorded. Free text is carried only
// as its SHA-256 (§7.1.0 Evidence payloads).
func RecordedFacts(t Tender, origin string) map[string]any {
	p := map[string]any{
		"tender_id": t.ID, "origin": origin, "title_sha256": evidence.HashText(t.Title),
		"client_id": t.ClientID, "reissues_tender_id": t.ReissuesTenderID,
		"received_at": t.ReceivedAt.UTC().Format(evidence.OccurredAtLayout),
	}
	if t.ClientReference != nil {
		p["client_reference_sha256"] = evidence.HashText(*t.ClientReference)
	}
	return p
}

// UpdatedFacts is the payload of TenderUpdated.
func UpdatedFacts(t Tender, fields []string) map[string]any {
	return map[string]any{"tender_id": t.ID, "fields": fields, "record_version": t.RecordVersion}
}

// MovedFacts is the payload of TenderMoved.
func MovedFacts(tenderID uuid.UUID, from, to State, cause string) map[string]any {
	return map[string]any{"tender_id": tenderID, "from_state": string(from), "to_state": string(to), "cause": cause}
}

// LifecycleEvent is the payload every lifecycle event carries: the Tender's
// state and the fields the reports group by, with chain_seq (§6.1, §7.1.0
// Reporting details). extra adds the event's own fields.
func LifecycleEvent(t Tender, chainSeq int64, extra map[string]any) map[string]any {
	p := map[string]any{
		"tender_id": t.ID, "state": string(t.State), "restricted": t.Restricted, "chain_seq": chainSeq,
		"state_changed_at": t.StateChangedAt.UTC().Format(time.RFC3339Nano),
	}
	setOpt(p, "sector", t.Sector)
	setOpt(p, "region", t.Region)
	setOpt(p, "estimated_value", t.EstimatedValue)
	setOpt(p, "estimated_value_currency", t.EstimatedValueCurrency)
	if t.BDOwnerUserID != nil {
		p["bd_owner_user_id"] = t.BDOwnerUserID.String()
	}
	if t.ClientID != nil {
		p["client_id"] = t.ClientID.String()
	}
	if t.SubmissionDeadline != nil {
		p["submission_deadline"] = t.SubmissionDeadline.UTC().Format(time.RFC3339Nano)
	}
	if t.TerminalAt != nil {
		p["terminal_at"] = t.TerminalAt.UTC().Format(time.RFC3339Nano)
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

// DetailsEvent is the payload of TenderDetailsChanged (§6.2.1.35): the
// reporting fields without the state.
func DetailsEvent(t Tender, chainSeq int64) map[string]any {
	p := LifecycleEvent(t, chainSeq, nil)
	delete(p, "state")
	delete(p, "state_changed_at")
	delete(p, "terminal_at")
	return p
}

func setOpt(p map[string]any, k string, v *string) {
	if v != nil {
		p[k] = *v
	}
}
