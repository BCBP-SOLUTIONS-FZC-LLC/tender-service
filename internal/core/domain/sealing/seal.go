package sealing

import "time"

// Seal is a canonical record signed with the tenant's sealing key and timestamped over its signature (§7.4.1, §7.4.3
// step 4). Hash is the hex SHA-256 of Canonical; SealedAt is the time of the signing call.
type Seal struct {
	Canonical  []byte
	Hash       string
	Signature  []byte
	KeyVersion int
	Token      []byte
	SealedAt   time.Time
}
