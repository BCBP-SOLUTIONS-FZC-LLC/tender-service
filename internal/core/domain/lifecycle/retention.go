package lifecycle

import (
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

const (
	EntryTenderPurged = "TenderPurged"
	EventPurged       = "TenderPurged"
)

func init() {
	evidence.RegisterShape(EntryTenderPurged, "tender_id", "counts")
}

// PurgedFacts is the TenderPurged entry of the tenant chain: the Tender and the rows removed per table (§19.2 step 6).
func PurgedFacts(tenderID uuid.UUID, counts map[string]int64) map[string]any {
	c := make(map[string]any, len(counts))
	for table, n := range counts {
		c[table] = n
	}
	return map[string]any{"tender_id": tenderID, "counts": c}
}

// PurgedEvent is the TenderPurged payload (§6.2.1.17).
func PurgedEvent(tenderID uuid.UUID) map[string]any {
	return map[string]any{"tender_id": tenderID}
}
