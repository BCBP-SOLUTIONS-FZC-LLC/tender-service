package lifecycle

import (
	"context"

	"github.com/google/uuid"
)

// StageTriggers runs the stage trigger check of the facts other modules commit (§7.1.34). The check runs after the
// fact's commit and writes in a transaction of its own. A failure is logged and ends the check, because the fact has
// committed, so none of the methods returns an error.
type StageTriggers interface {
	// DocumentRole checks a document version whose role was set or changed.
	DocumentRole(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, role string)
}
