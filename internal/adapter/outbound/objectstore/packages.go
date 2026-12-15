package objectstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.PackageObjects = (*Packages)(nil)

// packagePartSize is the part a large archive is uploaded in; the largest archive of 4 GiB stays far below the 10000
// parts of one upload.
const packagePartSize = 32 << 20

// Packages is the artifact bucket as Client Packaging uses it for archives and converted copies (LLD §7.4.26).
type Packages struct {
	client  *s3.Client
	bucket  string
	timeout time.Duration
}

func NewPackages(client *s3.Client, bucket string, timeout time.Duration) *Packages {
	return &Packages{client: client, bucket: bucket, timeout: timeout}
}

// PutIfAbsent writes the object only when the key is free. A body that fits one part is a single conditional put; a larger
// one is a multipart upload completed with the same condition.
func (p *Packages) PutIfAbsent(ctx context.Context, key string, body io.Reader, size int64, metadata map[string]string) error {
	first, err := readPart(body)
	if err != nil {
		return unavailable(err)
	}
	if int64(len(first)) < packagePartSize {
		return p.putOne(ctx, key, first, metadata)
	}
	return p.putMultipart(ctx, key, first, body, metadata)
}

func readPart(body io.Reader) ([]byte, error) {
	buf := make([]byte, packagePartSize)
	n, err := io.ReadFull(body, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return buf[:n], err
}

func (p *Packages) putOne(ctx context.Context, key string, body []byte, metadata map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	_, err := p.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &p.bucket, Key: &key, Body: bytes.NewReader(body), Metadata: metadata, IfNoneMatch: aws.String("*"),
	})
	if isPreconditionFailed(err) {
		return port.ErrObjectExists
	}
	return classify(err)
}

func (p *Packages) putMultipart(ctx context.Context, key string, first []byte, rest io.Reader, metadata map[string]string) (err error) {
	start, cancel := context.WithTimeout(ctx, p.timeout)
	created, err := p.client.CreateMultipartUpload(start, &s3.CreateMultipartUploadInput{Bucket: &p.bucket, Key: &key, Metadata: metadata})
	cancel()
	if err != nil {
		return classify(err)
	}
	id := created.UploadId
	defer func() {
		if err != nil {
			abort, stop := context.WithTimeout(context.WithoutCancel(ctx), p.timeout)
			defer stop()
			_, _ = p.client.AbortMultipartUpload(abort, &s3.AbortMultipartUploadInput{Bucket: &p.bucket, Key: &key, UploadId: id})
		}
	}()
	var parts []types.CompletedPart
	for n, chunk := int32(1), first; len(chunk) > 0; n++ {
		etag, err := p.uploadPart(ctx, key, id, n, chunk)
		if err != nil {
			return err
		}
		parts = append(parts, types.CompletedPart{ETag: etag, PartNumber: aws.Int32(n)})
		if chunk, err = readPart(rest); err != nil {
			return unavailable(err)
		}
	}
	done, stop := context.WithTimeout(ctx, p.timeout)
	defer stop()
	_, err = p.client.CompleteMultipartUpload(done, &s3.CompleteMultipartUploadInput{
		Bucket: &p.bucket, Key: &key, UploadId: id, IfNoneMatch: aws.String("*"), MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if isPreconditionFailed(err) {
		return port.ErrObjectExists
	}
	return classify(err)
}

func (p *Packages) uploadPart(ctx context.Context, key string, id *string, n int32, chunk []byte) (*string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	out, err := p.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: &p.bucket, Key: &key, UploadId: id, PartNumber: &n, Body: bytes.NewReader(chunk)})
	if err != nil {
		return nil, classify(err)
	}
	return out.ETag, nil
}

func (p *Packages) Open(ctx context.Context, key string) (io.ReadCloser, map[string]string, error) {
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &p.bucket, Key: &key})
	if err != nil {
		return nil, nil, classify(err)
	}
	return out.Body, out.Metadata, nil
}

func (p *Packages) ReadRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	rng := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &p.bucket, Key: &key, Range: &rng})
	if err != nil {
		return nil, classify(err)
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, unavailable(err)
	}
	return b, nil
}

func (p *Packages) Head(ctx context.Context, key string) (port.PackageObjectInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	out, err := p.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &p.bucket, Key: &key})
	if err != nil {
		return port.PackageObjectInfo{}, classify(err)
	}
	return port.PackageObjectInfo{Size: aws.ToInt64(out.ContentLength), VersionID: aws.ToString(out.VersionId), Metadata: out.Metadata}, nil
}

func (p *Packages) DeleteVersion(ctx context.Context, key, versionID string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	in := &s3.DeleteObjectInput{Bucket: &p.bucket, Key: &key}
	if versionID != "" {
		in.VersionId = &versionID
	}
	_, err := p.client.DeleteObject(ctx, in)
	if err := classify(err); err != nil && !errors.Is(err, port.ErrObjectMissing) {
		return err
	}
	return nil
}

func (p *Packages) LockUntil(ctx context.Context, key string, until time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	_, err := p.client.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{
		Bucket: &p.bucket, Key: &key,
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(until)},
	})
	return classify(err)
}
