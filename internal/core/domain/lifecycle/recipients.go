package lifecycle

import "github.com/google/uuid"

// Recipients is the recipient list of an event about a Tender (§6.2.3.1): department entries on an ordinary Tender,
// user entries on a restricted one. It is never nil, so the payload carries an empty list when no one qualifies.
func Recipients(restricted bool, departments, holders []uuid.UUID) []map[string]any {
	out := []map[string]any{}
	kind, ids := "department", departments
	if restricted {
		kind, ids = "user", holders
	}
	for _, id := range ids {
		if id != uuid.Nil {
			out = append(out, map[string]any{"kind": kind, "id": id.String()})
		}
	}
	return out
}
