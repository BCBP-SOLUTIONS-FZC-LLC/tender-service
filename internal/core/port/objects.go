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
	CopyFromIntake(ctx context.Context, intakeKey, key string) (ObjectInfo, error)
	Copy(ctx context.Context, srcKey, srcVersionID, key string) (ObjectInfo, error)
	Delete(ctx context.Context, key, versionID string) error
	StartUpload(ctx context.Context, key string, metadata map[string]string) (uploadID string, err error)
	UploadPart(ctx context.Context, key, uploadID string, part int32, body []byte) error
	CompleteUpload(ctx context.Context, key, uploadID string) (versionID string, err error)
}
