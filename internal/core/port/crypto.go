package port

import (
	"context"
	"crypto"
	"crypto/x509"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
)

type Protected struct {
	Table      string
	RowID      uuid.UUID
	Ciphertext string
}

type Encrypter interface {
	Encrypt(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plaintext []byte) (string, error)
	Decrypt(ctx context.Context, tenantID uuid.UUID, items []Protected) ([][]byte, error)
}

// KeyService issues and unwraps the per-object data keys of document envelope encryption under the tenant's document
// key (LLD §7.2.19). A data key never leaves platform-encryption's type: the caller persists its Wrapped and Version,
// seals with it, and closes it. A key seals each part number with one content only, so it serves one object. A key
// opened again by UnwrapDataKey only opens (LLD §7.2.19 step 4).
type KeyService interface {
	// DataKey issues a new data key for the row; it is refused for a departing tenant (LLD §3.10).
	DataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID) (*envelope.DataKey, error)
	UnwrapDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error)
	// UnwrapDataKeyForResume is UnwrapDataKey with a key that can also seal, for a resumed upload alone. Call it only
	// when the source is pinned and every uploaded part is compared with its reseal (LLD §7.2.19 step 4).
	UnwrapDataKeyForResume(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error)
	// Rebind wraps an object's data key again for another row, because a wrapped key opens for its own row only; the
	// object bytes do not change (LLD §7.2.7 step 3).
	Rebind(ctx context.Context, tenantID uuid.UUID, fromTable string, fromRow uuid.UUID, toTable string, toRow uuid.UUID,
		wrapped string) (rewrapped string, keyVersion int, err error)
}

// RecordKeys issues and unwraps the data keys of stored objects the service alone may read, such as a pricing package
// or a tenant export: they are under the tenant's erasure key, which Ingestion cannot decrypt (LLD §12.11).
type RecordKeys interface {
	// RecordsDataKey is refused for a departing tenant (LLD §3.10).
	RecordsDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID) (*envelope.DataKey, error)
	UnwrapRecordsDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error)
}

// SigningKeys signs a SHA-256 digest with the tenant's sealing key in the key service and reads the public key of a
// key version for verification; the private key never leaves the key service (LLD §7.4.1, §16.16).
type SigningKeys interface {
	// Sign signs with the given key version, or with the current one when keyVersion is 0.
	Sign(ctx context.Context, tenantID uuid.UUID, keyVersion int, digest []byte) (signature []byte, signedWith int, err error)
	LatestVersion(ctx context.Context, tenantID uuid.UUID) (int, error)
	PublicKey(ctx context.Context, tenantID uuid.UUID, keyVersion int) (crypto.PublicKey, error)
	// Chain reads the certificate chain of a key version, leaf first, which Platform issues for the sealing key.
	Chain(ctx context.Context, tenantID uuid.UUID, keyVersion int) ([]*x509.Certificate, error)
}

// Timestamps obtains an RFC 3161 token over the SHA-256 of a signature value from the timestamp service, refusing a
// reply that is not granted, does not match the request or does not chain to the trust bundle (LLD §16.17).
type Timestamps interface {
	Stamp(ctx context.Context, signature []byte) (token []byte, at time.Time, err error)
}

// PDFSeal is what a PAdES seal of an artifact carries (LLD §7.4.13 step 13): the rendered PDF, the approver's signature
// image as the visible mark, and the signed facts about the approver.
type PDFSeal struct {
	PDF                []byte
	SignatureImage     []byte
	ApproverID         uuid.UUID
	DepartmentID       uuid.UUID
	RoleLevel          string
	AuthTime           time.Time
	SignatureImageHash string
}

// PDFSealed is the sealed PDF with the key version that signed it and the time of signing.
type PDFSealed struct {
	PDF        []byte
	KeyVersion int
	// TSAProfile is the timestamp authority profile that issued the signature's timestamp.
	TSAProfile string
	SealedAt   time.Time
}

// PDFSealer seals a PDF with the tenant's sealing key in PAdES form, timestamped by an authority that chains to the
// trust bundle (LLD §7.4.1 step 5, §16.17).
type PDFSealer interface {
	SealPDF(ctx context.Context, tenantID uuid.UUID, in PDFSeal) (PDFSealed, error)
}

// Signatures reads an approver's signature image from the User Profile service and fetches it from its presigned link
// inside the same call, checking its hash; the link is never kept (LLD §7.4.13 steps 10 to 12, §16.5).
type Signatures interface {
	Signature(ctx context.Context, tenantID, userID uuid.UUID) (image []byte, hash string, err error)
}
