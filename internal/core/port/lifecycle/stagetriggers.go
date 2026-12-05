package lifecycle

import (
	"context"

	"github.com/google/uuid"
)

// KeyFieldValue is a Key Tender Information field extracted with outcome found, with its interpreted value.
type KeyFieldValue struct {
	Key   string
	Value any
}

// StageTriggers runs the stage trigger check of the facts other modules commit (§7.1.34). The check runs after the
// fact's commit and writes in a transaction of its own. A failure is logged and ends the check, because the fact has
// committed, so none of the methods returns an error.
type StageTriggers interface {
	// DocumentRole checks a document version whose role was set or changed.
	DocumentRole(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, role string)
	// KeyFields checks the found fields of a Key Tender Information version that was created.
	KeyFields(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, found []KeyFieldValue)
	// Decision checks a decision of the kind that was sealed.
	Decision(ctx context.Context, tenantID, tenderID, decisionID uuid.UUID, kind string)
}
