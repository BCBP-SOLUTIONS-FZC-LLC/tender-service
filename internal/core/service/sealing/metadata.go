package sealing

import (
	"strconv"
	"time"
)

// Metadata keys of a sealed object, written beside the wrapped data key and read back by the
// reconcilers and the durability job (§7.4.13 step 14, §7.4.15 step 14).
const (
	metaWrappedKey   = "wrapped-data-key"
	metaTender       = "tender-id"
	metaApprover     = "approver"
	metaRoles        = "approver-roles"
	metaDepartments  = "approver-departments"
	metaTask         = "task-id"
	metaAuthTime     = "auth-time"
	metaSignature    = "signature-image-hash"
	metaDepartment   = "department"
	metaKeyVersion   = "key-version"
	metaSealedHash   = "sealed-hash"
	metaStoredHash   = "stored-hash"
	metaSealedAt     = "sealed-at"
	metaEmbeddedHash = "embedded-file-hash"
	metaSealVersion  = "seal-version"
	metaTSAProfile   = "tsa-profile"
)

// The seal format version and timestamp authority profile of a sealed object that carries neither in its metadata, an
// object an earlier build wrote: the first format and the one profile, which are also the column defaults.
const (
	defaultSealVersion = 1
	defaultTSAProfile  = "platform"
)

// sealFacts reads the seal format version and the timestamp authority profile from a sealed object's metadata.
func sealFacts(meta map[string]string) (version int, profile string) {
	version, profile = defaultSealVersion, defaultTSAProfile
	if v, err := strconv.Atoi(meta[metaSealVersion]); err == nil && v > 0 {
		version = v
	}
	if p := meta[metaTSAProfile]; p != "" {
		profile = p
	}
	return version, profile
}

// micro is t in UTC at the precision the database keeps, so that a time a seal covers equals the time read back from its row.
func micro(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
