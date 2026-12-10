package authoring

import "encoding/json"

// TableWaiver is the protected table of the two-person rule waivers, the table name of a reason's encryption context.
const TableWaiver = "two_person_rule_waiver"

// WaiverReason reads the reason of a decrypted waiver column. A column an erasure replaced with its tombstone holds no
// reason and answers nil (§7.3.24 step 9).
func WaiverReason(plain []byte) (*string, error) {
	var f struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(plain, &f); err != nil {
		return nil, err
	}
	if f.Reason == "" {
		return nil, nil
	}
	return &f.Reason, nil
}
