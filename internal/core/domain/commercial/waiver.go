package commercial

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// TableWaiver is the protected table of the waivers (§3.10) and the table name of the reason's encryption context.
const TableWaiver = "two_person_rule_waiver"

// MaxReasonChars is the longest reason of a switch-off (§7.6.14 step 5).
const MaxReasonChars = 2000

// Waiver is one period in which the tenant had the two-person rule switched off, with the reason given (§3.8).
type Waiver struct {
	ID            uuid.UUID
	TenantID      uuid.UUID
	SwitchedOffAt time.Time
	SwitchedOffBy uuid.UUID
	SwitchedOnAt  *time.Time
	// Protected is the encrypted reason (§3.10).
	Protected string
}

type waiverFields struct {
	Reason string `json:"reason,omitempty"`
}

// SealReason is the plaintext of a waiver's protected column.
func SealReason(reason string) ([]byte, error) {
	return json.Marshal(waiverFields{Reason: reason})
}

// OpenReason reads the reason of a decrypted protected column. A column an erasure replaced with its tombstone holds no
// reason and answers nil.
func OpenReason(plain []byte) (*string, error) {
	var f waiverFields
	if err := json.Unmarshal(plain, &f); err != nil {
		return nil, err
	}
	if f.Reason == "" {
		return nil, nil
	}
	return &f.Reason, nil
}
