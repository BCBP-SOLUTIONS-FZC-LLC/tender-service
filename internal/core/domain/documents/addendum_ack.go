package documents

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

// AddendumAcknowledged is the key of the returnable each live addendum Version adds, suffixed with the Version id (§2.8.1).
const AddendumAcknowledged = "addendum_acknowledged"

// AddendumKey is the field key of the returnable of the addendum Version.
func AddendumKey(versionID uuid.UUID) string { return AddendumAcknowledged + ":" + versionID.String() }

// ParseAddendumKey reads the Version id from the key of an addendum returnable. The second result is false for any
// other key, and a key of this form with no Version id answers a nil id and true, so a caller names it not found.
func ParseAddendumKey(key string) (uuid.UUID, bool) {
	rest, ok := strings.CutPrefix(key, AddendumAcknowledged+":")
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(rest)
	if err != nil {
		return uuid.Nil, true
	}
	return id, true
}

// AddendumAck is the acknowledgement mark of a live addendum Version, held on the Version row. The mark is null until a
// person or a client letter sets it, and a withdrawn mark leaves the person and the time of the last change.
type AddendumAck struct {
	VersionID uuid.UUID
	Mark      *string
	MarkedBy  *uuid.UUID
	MarkedAt  *time.Time
	// Revision is the record version of the Version row, which a change of the mark raises.
	Revision int64
}

// Field is the returnable the acknowledgement stands for, so its status and moves are those of every other returnable.
func (a AddendumAck) Field() KeyField {
	return KeyField{
		Key: AddendumKey(a.VersionID), Group: ReturnablesGroup, Outcome: OutcomeFound, Provenance: ProvenanceDocument, Verification: Unverified,
		Extracts: []Extract{}, ReturnableMark: a.Mark, ReturnableMarkedBy: a.MarkedBy, ReturnableMarkedAt: a.MarkedAt, Revision: int(a.Revision), //nolint:gosec // a record version stays far below the int range
	}
}

// AddendumMarkedFacts are the facts of the ReturnableMarked entry of an addendum returnable. It names no Key Tender
// Information version.
func AddendumMarkedFacts(versionID uuid.UUID, status string) map[string]any {
	return map[string]any{"field_key": AddendumKey(versionID), "status": status}
}
