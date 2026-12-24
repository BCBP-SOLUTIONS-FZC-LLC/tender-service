package port

import (
	"context"
	"errors"
	"io"
	"time"
)

var ErrObjectMissing = errors.New("object is missing")

type ObjectInfo struct {
	Size      int64
	SHA256    string // base64, as S3 reports the checksum
	VersionID string
	Metadata  map[string]string
}

// UploadedPart is one part of an upload under way, with the base64 SHA-256 of its bytes.
type UploadedPart struct {
	Number int32
	SHA256 string
}

type PresignedPut struct {
	URL     string
	Headers map[string]string
}

// ObjectStore is the document bucket (§16.15). Keys are tenant-prefixed by the caller.
type ObjectStore interface {
	PresignPut(ctx context.Context, key, sha256Base64 string, size int64, ttl time.Duration) (PresignedPut, error)
	PresignGet(ctx context.Context, key, versionID string, ttl time.Duration) (string, error)
	Head(ctx context.Context, key string) (ObjectInfo, error)
	Get(ctx context.Context, key, versionID string) (io.ReadCloser, error)
	GetRange(ctx context.Context, key, versionID string, offset, length int64) ([]byte, error)
	Copy(ctx context.Context, srcKey, srcVersionID, key string) (ObjectInfo, error)
	Delete(ctx context.Context, key, versionID string) error
	// DeleteStaged removes every version and delete marker of a staging key, so no plain bytes stay readable
	// (LLD §7.2.19 step 7).
	DeleteStaged(ctx context.Context, key string) error
	StartUpload(ctx context.Context, key string, metadata map[string]string) (uploadID string, err error)
	// UploadPart sends the part with its SHA-256 checksum, which the store checks (§7.2.19 step 3).
	UploadPart(ctx context.Context, key, uploadID string, part int32, body []byte) error
	// ListParts lists the parts of an upload under way in part order. An upload that is gone answers ErrObjectMissing.
	ListParts(ctx context.Context, key, uploadID string) ([]UploadedPart, error)
	CompleteUpload(ctx context.Context, key, uploadID string) (versionID string, err error)
	// AbortUpload drops the parts of an upload that will not be completed, so the bucket keeps no incomplete upload.
	AbortUpload(ctx context.Context, key, uploadID string) error
}

// StagingTagger marks a staging object version as recorded, which keeps it from the lifecycle rule that removes
// uploads nobody recorded (LLD §16.15).
type StagingTagger interface {
	MarkRecorded(ctx context.Context, key, versionID string) error
	// CheckBucket answers nil when the document bucket answers. The storage says "missing" for an object of a bucket
	// that is not there too, so a caller that acts on a missing object asks first (LLD §7.2.22 step 3).
	CheckBucket(ctx context.Context) error
}

// ErrObjectExists is a conditional put that found an object under the key.
var ErrObjectExists = errors.New("object exists")

// SealedInfo is what the durability check reads of a sealed object (LLD §7.4.14 step 10).
type SealedInfo struct {
	SHA256      string // base64, as S3 reports the checksum
	RetainUntil time.Time
	Compliance  bool
	Metadata    map[string]string
}

// SealedObjects is the artifact bucket of sealed artifacts and Submission records: a put that refuses an existing
// object and locks the new one in compliance mode until retainUntil (LLD §7.4.13 step 14, §7.4.15 step 14).
type SealedObjects interface {
	PutSealed(ctx context.Context, key string, body []byte, retainUntil time.Time, metadata map[string]string) error
	GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error)
	HeadSealed(ctx context.Context, key string) (SealedInfo, error)
}

// SealedObject is one object of a listing of the artifact bucket.
type SealedObject struct {
	Key        string
	ModifiedAt time.Time
}

// SealedListing lists the artifact bucket by key prefix, in key order, until fn returns an error. The durability
// reconciler reads it for the orphan count (LLD §7.4.14 step 13).
type SealedListing interface {
	ListSealed(ctx context.Context, prefix string, fn func(SealedObject) error) error
}
