package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var (
	_ port.SealedObjects = (*Sealed)(nil)
	_ port.SealedListing = (*Sealed)(nil)
)

// Sealed is the artifact bucket, whose objects are written once under a compliance-mode object lock (LLD §7.4.13 step 14).
type Sealed struct {
	client  *s3.Client
	bucket  string
	timeout time.Duration
}

func NewSealed(client *s3.Client, bucket string, timeout time.Duration) *Sealed {
	return &Sealed{client: client, bucket: bucket, timeout: timeout}
}

// PutSealed writes the object only when the key is free; an existing object answers port.ErrObjectExists.
func (s *Sealed) PutSealed(ctx context.Context, key string, body []byte, retainUntil time.Time, metadata map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	sum := sha256.Sum256(body)
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.bucket, Key: &key, Body: bytes.NewReader(body), Metadata: metadata,
		IfNoneMatch:               aws.String("*"),
		ChecksumSHA256:            aws.String(base64.StdEncoding.EncodeToString(sum[:])),
		ObjectLockMode:            types.ObjectLockModeCompliance,
		ObjectLockRetainUntilDate: aws.Time(retainUntil),
	})
	if isPreconditionFailed(err) {
		return port.ErrObjectExists
	}
	return classify(err)
}

func (s *Sealed) GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key, ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		return nil, nil, classify(err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, nil, unavailable(err)
	}
	return body, out.Metadata, nil
}

func (s *Sealed) HeadSealed(ctx context.Context, key string) (port.SealedInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key, ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		return port.SealedInfo{}, classify(err)
	}
	return port.SealedInfo{
		SHA256:      aws.ToString(out.ChecksumSHA256),
		RetainUntil: aws.ToTime(out.ObjectLockRetainUntilDate),
		Compliance:  out.ObjectLockMode == types.ObjectLockModeCompliance,
		Metadata:    out.Metadata,
	}, nil
}

// ListSealed reads the objects under the prefix a page at a time, each page under the call timeout, and hands them to fn in
// key order.
func (s *Sealed) ListSealed(ctx context.Context, prefix string, fn func(port.SealedObject) error) error {
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := s.listPage(ctx, pages)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			if err := fn(port.SealedObject{Key: aws.ToString(o.Key), ModifiedAt: aws.ToTime(o.LastModified)}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Sealed) listPage(ctx context.Context, pages *s3.ListObjectsV2Paginator) (*s3.ListObjectsV2Output, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	page, err := pages.NextPage(ctx)
	return page, classify(err)
}

func isPreconditionFailed(err error) bool {
	var re interface{ HTTPStatusCode() int }
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed {
		return true
	}
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "PreconditionFailed"
}
