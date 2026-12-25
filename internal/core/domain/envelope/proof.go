package envelope

import (
	"strconv"

	"github.com/google/uuid"
)

// The metadata of the stored object of an encrypted file (LLD §7.2.19 step 2). The last two let a restored row be
// rebuilt from its object (§20.6 row Scan states).
const (
	MetaWrappedKey   = "wrapped-data-key"
	MetaKeyVersion   = "data-key-version"
	MetaBoundVersion = "bound-version-id"
	MetaContentHash  = "content-sha256"
)

// Proof is what an object's metadata proves about the file it stores.
type Proof struct {
	WrappedKey   string
	KeyVersion   int
	BoundVersion uuid.UUID
}

// ProofOf answers false unless the metadata names the wrapped data key, its version, the version the key is bound to
// and the hex SHA-256 given.
func ProofOf(metadata map[string]string, sha256 string) (Proof, bool) {
	// A value that does not parse is the zero value, and proves nothing.
	version, _ := strconv.Atoi(metadata[MetaKeyVersion])
	bound, _ := uuid.Parse(metadata[MetaBoundVersion])
	p := Proof{WrappedKey: metadata[MetaWrappedKey], KeyVersion: version, BoundVersion: bound}
	if p.WrappedKey == "" || version == 0 || bound == uuid.Nil || metadata[MetaContentHash] != sha256 {
		return Proof{}, false
	}
	return p, true
}
