package authoring

import (
	"time"

	"github.com/google/uuid"
)

// Evidence entry types this module appends; their payload shapes are §7.3.27.
const (
	EntryDeliverableMoved   = "DeliverableMoved"
	EntryDepartmentDeclined = "DepartmentDeclined"
)

// Causes of DeliverableMoved (§7.3.27).
const (
	CauseCreated   = "created"
	CauseAbandoned = "abandoned"
	CauseStageEnd  = "stage_ended"
)

func MovedFacts(d Deliverable, from *DeliverableState, cause string, sections []uuid.UUID, reasonHash *string) map[string]any {
	f := "(none)"
	if from != nil {
		f = string(*from)
	}
	p := map[string]any{
		"deliverable_id": d.ID, "from_state": f, "to_state": string(d.State), "cause": cause, "section_ids": idStrings(sections),
	}
	if reasonHash != nil {
		p["reason_hash"] = *reasonHash
	}
	return p
}

// ChangedEvent is the payload of TenderDeliverableChanged (§6.2.3.16).
func ChangedEvent(d Deliverable, chainSeq int64, at time.Time) map[string]any {
	return map[string]any{
		"tender_id": d.TenderID, "deliverable_id": d.ID, "stage_id": d.StageID, "package_id": optID(d.PackageID),
		"deliverable_key": d.Key, "owning_department_id": d.OwningDepartmentID,
		"contributing_department_ids": idStrings(d.ContributingDepartments), "state": string(d.State),
		"prepare_node_key": d.Nodes.Prepare, "review_node_key": d.Nodes.Review, "approve_node_key": d.Nodes.Approve,
		"record_version": d.RecordVersion, "chain_seq": chainSeq, "occurred_at": at.UTC().Format(time.RFC3339Nano),
	}
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

func optID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}
