package lifecycle

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

const (
	EntryTenderRecorded = "TenderRecorded"
	EntryTenderUpdated  = "TenderUpdated"
	EntryTenderMoved    = "TenderMoved"
	EntryStageStarted   = "StageStarted"
	EntryClassified     = "ClassificationCorrected"
	EntryStageMoved     = "StageMoved"
	EntryStageCancelled = "StageCancelled"
	EntryStartRefused   = "StageStartRefused"
	EntryFailureRecord  = "TerminalFailureRecorded"
	EntryBindingChanged = "StageBindingChanged"
	EntryFailureResolve = "TerminalFailureResolved"
	EntryShared         = "DepartmentsShared"
	EntryUnshared       = "DepartmentsUnshared"
	EntryGrantRequested = "GrantRequested"
	EntryGrantRevoked   = "GrantRevoked"
	EntryRestricted     = "RestrictionApplied"
)

const (
	CauseAcceptance             = "acceptance"
	CauseHold                   = "hold"
	CauseResume                 = "resume"
	CauseCounterpartyWithdrawal = "counterparty_withdrawal"
	CauseLapseConfirmed         = "lapse_confirmed"
	CauseContractExecuted       = "contract_executed"
	CauseTenderClosed           = "tender_closed"
	CauseStartRefused           = "start_refused"
	CauseStageCancelled         = "cancelled_by_admin"
	CauseWorkflowFinished       = "workflow_finished"
	CauseWorkflowAssignment     = "workflow_assignment"
	CauseAddendumConfirmation   = "addendum_confirmation"
	CauseStrategyRevision       = "strategy_revision"
	CausePackageWorkflowsEnded  = "package_workflows_ended"
)

func init() {
	evidence.RegisterShape(EntryTenderRecorded, "tender_id", "origin", "title_sha256", "client_id",
		"client_reference_sha256", "reissues_tender_id", "received_at")
	evidence.RegisterShape(EntryTenderUpdated, "tender_id", "fields", "new_values_sha256", "record_version")
	evidence.RegisterShape(EntryTenderMoved, "tender_id", "from_state", "to_state", "cause", "text_sha256",
		"at_counterparty_request", "document_version_id", "decision_id", "decision_kind", "response_id", "response_kind", "submission_id",
		"submission_kind")
	evidence.RegisterShape(EntryClassified, "axis", "previous", "value", "kind", "note_sha256")
	evidence.RegisterShape(EntryStageStarted, "stage_id", "tender_id", "stage_type", "package_id", "workflow_id",
		"workflow_version_id", "started_by", "cause")
	evidence.RegisterShape(EntryStageMoved, "stage_id", "tender_id", "stage_type", "from_state", "to_state", "cause", "decision_id",
		"decision_kind", "response_id", "response_kind", "submission_id", "submission_kind")
	evidence.RegisterShape(EntryStageCancelled, "stage_id", "tender_id", "stage_type", "from_state", "cause", "text_sha256")
	evidence.RegisterShape(EntryStartRefused, "stage_id", "tender_id", "stage_type", "error_code", "attempts")
	evidence.RegisterShape(EntryGrantRequested, "tender_id", "user_id", "access_level", "expires_at", "text_sha256")
	evidence.RegisterShape(EntryGrantRevoked, "tender_id", "user_id")
	evidence.RegisterShape(EntryRestricted, "tender_id", "departments_version", "retained_count")
	evidence.RegisterShape(EntryShared, "tender_id", "department_id", "departments_version")
	evidence.RegisterShape(EntryUnshared, "tender_id", "department_id", "departments_version")
	evidence.RegisterShape(EntryFailureResolve, "failure_id", "operation", "subject_id", "resolution", "text_sha256")
	evidence.RegisterShape(EntryBindingChanged, "workflow_id", "stage_type", "per_package", "removed")
	evidence.RegisterShape(EntryFailureRecord, "failure_id", "operation", "subject_id", "error_code", "attempts")
}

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

// UpdatedFacts names the changed fields and holds the SHA-256 of their new values in t, as one JSON object with
// sorted keys (§7.1.2 step 5). The entry holds no value itself.
func UpdatedFacts(t Tender, fields []string) map[string]any {
	values := map[string]any{}
	for _, f := range fields {
		switch f {
		case "title":
			values[f] = t.Title
		case "client_id":
			values[f] = t.ClientID
		case "client_reference":
			values[f] = t.ClientReference
		case "expected_issue_date":
			values[f] = t.ExpectedIssueDate
		case "estimated_value":
			values["estimated_value"], values["estimated_value_currency"] = t.EstimatedValue, t.EstimatedValueCurrency
		case "bd_owner_user_id":
			values[f] = t.BDOwnerUserID
		case "win_probability_pct":
			values[f] = t.WinProbabilityPct
		case "sector":
			values[f] = t.Sector
		case "region":
			values[f] = t.Region
		case "bid_cost":
			values["bid_cost_hours"], values["bid_cost_amount"], values["bid_cost_currency"] =
				t.BidCostHours, t.BidCostAmount, t.BidCostCurrency
		}
	}
	// The values are strings, numbers, identifiers and nulls, which always marshal.
	raw, _ := json.Marshal(values)
	return map[string]any{
		"tender_id": t.ID, "fields": fields, "new_values_sha256": evidence.HashText(string(raw)), "record_version": t.RecordVersion,
	}
}

func MovedFacts(tenderID uuid.UUID, from, to State, cause string) map[string]any {
	return map[string]any{"tender_id": tenderID, "from_state": string(from), "to_state": string(to), "cause": cause}
}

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

func StageStartedFacts(s Stage, cause string) map[string]any {
	var pkg any
	if s.PackageID != nil {
		pkg = s.PackageID.String()
	}
	return map[string]any{
		"stage_id": s.ID, "tender_id": s.TenderID, "stage_type": s.Type, "package_id": pkg, "workflow_id": s.WorkflowID,
		"workflow_version_id": s.WorkflowVersionID, "started_by": s.StartedBySubjectID, "cause": cause,
	}
}

func StageMovedFacts(s LiveStage, to, cause string) map[string]any {
	return map[string]any{
		"stage_id": s.ID, "tender_id": s.TenderID, "stage_type": s.Type, "from_state": s.State, "to_state": to, "cause": cause,
	}
}
