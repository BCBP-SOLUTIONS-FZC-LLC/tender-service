package lifecycle

import (
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

const EntryRestoreApplied = "RestoreApplied"

func init() {
	evidence.RegisterShape(EntryRestoreApplied, "restore_point", "superseded_anchors")
}

// RestorePointText is the restore point as the RestoreApplied entry records it (§20.6).
func RestorePointText(point time.Time) string {
	return point.UTC().Format(time.RFC3339Nano)
}

// RestoreFacts is the RestoreApplied entry of the tenant chain: the restore point and the anchors it superseded.
func RestoreFacts(point time.Time, anchors []string) map[string]any {
	list := make([]any, len(anchors))
	for i, a := range anchors {
		list[i] = a
	}
	return map[string]any{"restore_point": RestorePointText(point), "superseded_anchors": list}
}

// InstanceStatusText is the status a Stage shows for an engine status (stage.engine_status).
func InstanceStatusText(s InstanceStatus) string {
	switch s {
	case InstancePaused:
		return EngineStatusPaused
	case InstanceDegraded:
		return EngineStatusDegraded
	case InstanceFailed:
		return EngineStatusFailed
	case InstanceRunning, InstanceCompleted, InstanceTerminated:
	}
	return EngineStatusRunning
}
