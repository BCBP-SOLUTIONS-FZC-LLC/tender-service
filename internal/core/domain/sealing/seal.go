package sealing

import "time"

// Seal is a canonical record signed with the tenant's sealing key and timestamped over its signature (§7.4.1, §7.4.3
// step 4). Version is the seal format version and TSAProfile the timestamp authority profile that issued Token; both are
// kept so a later verification reads the bundle and the rules the seal was made under. Hash is the hex SHA-256 of
// Canonical; SealedAt is the time of the signing call.
type Seal struct {
	Version    int
	Canonical  []byte
	Hash       string
	Signature  []byte
	KeyVersion int
	Token      []byte
	TSAProfile string
	SealedAt   time.Time
}
