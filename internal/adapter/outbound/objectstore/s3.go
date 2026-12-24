// Package objectstore is the document bucket on S3 (LLD §16.15).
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
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type Config struct {
	DocumentBucket string
	CallTimeout    time.Duration // HEAD, DELETE and each part (§16.15)
	CopyTimeout    time.Duration
}

type Store struct {
	client  *s3.Client
	presign *s3.PresignClient
	cfg     Config
}

func New(client *s3.Client, cfg Config) *Store {
	return &Store{client: client, presign: s3.NewPresignClient(client), cfg: cfg}
}

// unrecorded is the tag of a staging write until the service records the file (§16.15).
func unrecorded(key string) *string {
	if !strings.HasPrefix(key, "staging/") {
		return nil
	}
	return aws.String("recorded=false")
}

// MarkRecorded sets the tag that keeps a staging object version from the lifecycle rule.
func (s *Store) MarkRecorded(ctx context.Context, key, versionID string) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	in := &s3.PutObjectTaggingInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key,
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("recorded"), Value: aws.String("true")}}},
	}
	if versionID != "" {
		in.VersionId = &versionID
	}
	_, err := s.client.PutObjectTagging(ctx, in)
	return classify(err)
}

// CheckBucket never answers ErrObjectMissing: a bucket that is not there says nothing about an object in it.
func (s *Store) CheckBucket(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.cfg.DocumentBucket}); err != nil {
		return unavailable(err)
	}
	return nil
}

func (s *Store) PresignPut(ctx context.Context, key, sha256Base64 string, size int64, ttl time.Duration) (port.PresignedPut, error) {
	req, err := s.presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key, ChecksumSHA256: &sha256Base64, ContentLength: &size, Tagging: unrecorded(key),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return port.PresignedPut{}, unavailable(err)
	}
	headers := map[string]string{}
	for k, v := range req.SignedHeader {
		if k != "Host" && len(v) > 0 {
			headers[k] = v[0]
		}
	}
	return port.PresignedPut{URL: req.URL, Headers: headers}, nil
}

func (s *Store) PresignGet(ctx context.Context, key, versionID string, ttl time.Duration) (string, error) {
	in := &s3.GetObjectInput{Bucket: &s.cfg.DocumentBucket, Key: &key}
	if versionID != "" {
		in.VersionId = &versionID
	}
	req, err := s.presign.PresignGetObject(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", unavailable(err)
	}
	return req.URL, nil
}

func (s *Store) Head(ctx context.Context, key string) (port.ObjectInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key, ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil {
		return port.ObjectInfo{}, classify(err)
	}
	return port.ObjectInfo{
		Size: aws.ToInt64(out.ContentLength), SHA256: aws.ToString(out.ChecksumSHA256), VersionID: aws.ToString(out.VersionId),
		Metadata: out.Metadata,
	}, nil
}

func (s *Store) Get(ctx context.Context, key, versionID string) (io.ReadCloser, error) {
	in := &s3.GetObjectInput{Bucket: &s.cfg.DocumentBucket, Key: &key}
	if versionID != "" {
		in.VersionId = &versionID
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, classify(err)
	}
	return out.Body, nil
}

func (s *Store) GetRange(ctx context.Context, key, versionID string, offset, length int64) ([]byte, error) {
	rng := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	in := &s3.GetObjectInput{Bucket: &s.cfg.DocumentBucket, Key: &key, Range: &rng}
	if versionID != "" {
		in.VersionId = &versionID
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, classify(err)
	}
	defer func() { _ = out.Body.Close() }()
	return io.ReadAll(out.Body)
}

func (s *Store) Copy(ctx context.Context, srcKey, srcVersionID, key string) (port.ObjectInfo, error) {
	src := s.cfg.DocumentBucket + "/" + srcKey
	if srcVersionID != "" {
		src += "?versionId=" + srcVersionID
	}
	return s.copy(ctx, src, key)
}

func (s *Store) copy(ctx context.Context, src, key string) (port.ObjectInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CopyTimeout)
	defer cancel()
	out, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key, CopySource: &src, MetadataDirective: types.MetadataDirectiveCopy,
	})
	if err != nil {
		return port.ObjectInfo{}, classify(err)
	}
	return port.ObjectInfo{VersionID: aws.ToString(out.VersionId)}, nil
}

// Delete removes one object version. A version already gone counts as deleted (§7.2.9 step 4).
func (s *Store) Delete(ctx context.Context, key, versionID string) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	in := &s3.DeleteObjectInput{Bucket: &s.cfg.DocumentBucket, Key: &key}
	if versionID != "" {
		in.VersionId = &versionID
	}
	_, err := s.client.DeleteObject(ctx, in)
	if err := classify(err); err != nil && !errors.Is(err, port.ErrObjectMissing) {
		return err
	}
	return nil
}

// DeleteStaged removes every version and delete marker of the key, as a purge does: the bucket keeps versions, so a plain
// delete would leave the plain bytes readable (§7.2.19 step 7).
func (s *Store) DeleteStaged(ctx context.Context, key string) error {
	r := &Retention{client: s.client, documents: s.cfg.DocumentBucket, timeout: s.cfg.CallTimeout}
	return r.DeleteDocumentObject(ctx, key)
}

func (s *Store) StartUpload(ctx context.Context, key string, metadata map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key, Metadata: metadata, ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		Tagging: unrecorded(key),
	})
	if err != nil {
		return "", classify(err)
	}
	return aws.ToString(out.UploadId), nil
}

func (s *Store) UploadPart(ctx context.Context, key, uploadID string, part int32, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	sum := sha256.Sum256(body)
	checksum := base64.StdEncoding.EncodeToString(sum[:])
	_, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key, UploadId: &uploadID, PartNumber: &part, Body: bytes.NewReader(body),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256, ChecksumSHA256: &checksum,
	})
	return classify(err)
}

func (s *Store) ListParts(ctx context.Context, key, uploadID string) ([]port.UploadedPart, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	parts, err := s.parts(ctx, key, uploadID)
	if err != nil {
		return nil, err
	}
	out := make([]port.UploadedPart, 0, len(parts))
	for _, p := range parts {
		out = append(out, port.UploadedPart{Number: aws.ToInt32(p.PartNumber), SHA256: aws.ToString(p.ChecksumSHA256)})
	}
	return out, nil
}

// parts lists an upload's parts in part order.
func (s *Store) parts(ctx context.Context, key, uploadID string) ([]types.CompletedPart, error) {
	var parts []types.CompletedPart
	pager := s3.NewListPartsPaginator(s.client, &s3.ListPartsInput{Bucket: &s.cfg.DocumentBucket, Key: &key, UploadId: &uploadID})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, classify(err)
		}
		for _, p := range page.Parts {
			parts = append(parts, types.CompletedPart{ETag: p.ETag, PartNumber: p.PartNumber, ChecksumSHA256: p.ChecksumSHA256})
		}
	}
	sort.Slice(parts, func(i, j int) bool { return aws.ToInt32(parts[i].PartNumber) < aws.ToInt32(parts[j].PartNumber) })
	return parts, nil
}

// CompleteUpload lists the parts already uploaded, so an upload resumed by a
// later pass completes with every part (§7.2.19 step 4).
func (s *Store) CompleteUpload(ctx context.Context, key, uploadID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	parts, err := s.parts(ctx, key, uploadID)
	if err != nil {
		return "", err
	}
	out, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: &s.cfg.DocumentBucket, Key: &key, UploadId: &uploadID, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return "", classify(err)
	}
	return aws.ToString(out.VersionId), nil
}

// AbortUpload drops an upload that will not be completed. An upload that is already gone counts as aborted.
func (s *Store) AbortUpload(ctx context.Context, key, uploadID string) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &s.cfg.DocumentBucket, Key: &key, UploadId: &uploadID})
	var gone *types.NoSuchUpload
	if errors.As(err, &gone) {
		return nil
	}
	return classify(err)
}

func classify(err error) error {
	if err == nil {
		return nil
	}
	var nf *types.NotFound
	var nk *types.NoSuchKey
	var api smithy.APIError
	if errors.As(err, &nf) || errors.As(err, &nk) {
		return port.ErrObjectMissing
	}
	if errors.As(err, &api) && (api.ErrorCode() == "NoSuchVersion" || api.ErrorCode() == "NotFound") {
		return port.ErrObjectMissing
	}
	var re interface{ HTTPStatusCode() int }
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return port.ErrObjectMissing
	}
	return unavailable(err)
}

func unavailable(err error) error {
	return errcode.Wrap(errcode.ObjectStoreUnavailable, "", fmt.Errorf("object store: %w", err))
}
