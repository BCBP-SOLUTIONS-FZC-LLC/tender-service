package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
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
	client *s3.Client
	bucket string
	limits SealedLimits
}

// SealedLimits are the ceilings of the calls on the artifact bucket (LLD §16.15).
type SealedLimits struct {
	Put        time.Duration // the put of an object of up to one part
	PutPerPart time.Duration // added to Put for each further part, whole or begun
	Read       time.Duration // a head, a listing page, and each part of a read
}

// EveryCall gives every call the same ceiling, whatever the object's size.
func EveryCall(d time.Duration) SealedLimits { return SealedLimits{Put: d, Read: d} }

func NewSealed(client *s3.Client, bucket string, limits SealedLimits) *Sealed {
	return &Sealed{client: client, bucket: bucket, limits: limits}
}

// PutSealed writes the object only when the key is free; an existing object answers port.ErrObjectExists.
func (s *Sealed) PutSealed(ctx context.Context, key string, body []byte, retainUntil time.Time, metadata map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, s.putCeiling(len(body)))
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

func (s *Sealed) putCeiling(size int) time.Duration {
	further := max(size-1, 0) / sealedPartSize
	return s.limits.Put + time.Duration(further)*s.limits.PutPerPart
}

// sealedPartSize is the range one read takes, and the step by which the put ceiling grows.
const sealedPartSize = 8 << 20

// sealedPart is one range of an object: its bytes, the whole object's size and its metadata.
type sealedPart struct {
	body     []byte
	size     int
	metadata map[string]string
}

// GetSealed reads the object in ranges, each under the read ceiling with one retry, so a large file is not bound by the
// time of one call (LLD §16.15). The keys are written once, so every range is of the same object.
func (s *Sealed) GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error) {
	first, err := s.readPart(ctx, key, 0)
	if err != nil {
		return nil, nil, err
	}
	body := append(make([]byte, 0, first.size), first.body...)
	for len(body) < first.size {
		next, err := s.readPart(ctx, key, len(body))
		if err != nil {
			return nil, nil, err
		}
		if len(next.body) == 0 {
			return nil, nil, unavailable(io.ErrUnexpectedEOF)
		}
		body = append(body, next.body...)
	}
	return body, first.metadata, nil
}

func (s *Sealed) readPart(ctx context.Context, key string, offset int) (sealedPart, error) {
	part, err := s.getRange(ctx, key, offset)
	if err != nil && !errors.Is(err, port.ErrObjectMissing) && ctx.Err() == nil {
		part, err = s.getRange(ctx, key, offset)
	}
	return part, err
}

func (s *Sealed) getRange(ctx context.Context, key string, offset int) (sealedPart, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.Read)
	defer cancel()
	in := &s3.GetObjectInput{
		Bucket: &s.bucket, Key: &key, Range: aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+sealedPartSize-1)),
	}
	// The retry is this adapter's, so that each attempt has the ceiling to itself.
	once := func(o *s3.Options) { o.RetryMaxAttempts = 1 }
	out, err := s.client.GetObject(ctx, in, once)
	var api smithy.APIError
	if offset == 0 && errors.As(err, &api) && api.ErrorCode() == "InvalidRange" {
		// An empty object has no range to ask for.
		in.Range = nil
		out, err = s.client.GetObject(ctx, in, once)
	}
	if err != nil {
		return sealedPart{}, classify(err)
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return sealedPart{}, unavailable(err)
	}
	size := len(body)
	if r := aws.ToString(out.ContentRange); r != "" {
		if size, err = strconv.Atoi(r[strings.LastIndexByte(r, '/')+1:]); err != nil {
			return sealedPart{}, unavailable(fmt.Errorf("content range %q: %w", r, err))
		}
	}
	return sealedPart{body: body, size: size, metadata: out.Metadata}, nil
}

func (s *Sealed) HeadSealed(ctx context.Context, key string) (port.SealedInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.Read)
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
	ctx, cancel := context.WithTimeout(ctx, s.limits.Read)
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
