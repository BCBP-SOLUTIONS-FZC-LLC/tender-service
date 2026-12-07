package profile

import "github.com/google/uuid"

// SealedGap is the description of a required-document gap, encrypted under the gap's own id.
type SealedGap struct {
	ID        uuid.UUID
	Protected string
}

// RequiredDocumentsInput is what the required-document check takes from outside its transaction: the Domain Profile
// and one sealed gap description for each role the Tender's Regime expects, by role. The check makes no peer call
// (§7.2.20 step 2). The zero value carries no profile and no description, so the check raises no gap and only closes the
// gaps whose role now has a live version.
type RequiredDocumentsInput struct {
	Profile Profile
	Gaps    map[string]SealedGap
}
