package objectstore

import (
	"context"
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.RetentionObjects = (*Retention)(nil)

// Retention deletes the objects of a purged Tender from the document bucket and the artifact bucket (LLD §19.2 steps 3
// and 4). Both buckets are versioned, so a delete names each version.
type Retention struct {
	client    *s3.Client
	documents string
	artifacts string
	timeout   time.Duration
	now       func() time.Time
}

func NewRetention(client *s3.Client, documentBucket, artifactBucket string, timeout time.Duration) *Retention {
	return &Retention{client: client, documents: documentBucket, artifacts: artifactBucket, timeout: timeout, now: time.Now}
}

type objectVersion struct {
	id     string
	marker bool
}

// versions lists every version and delete marker of exactly this key.
func (r *Retention) versions(ctx context.Context, bucket, key string) ([]objectVersion, error) {
	var out []objectVersion
	in := &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &key}
	for {
		page, err := r.listPage(ctx, in)
		if err != nil {
			return nil, err
		}
		for _, v := range page.Versions {
			if aws.ToString(v.Key) == key {
				out = append(out, objectVersion{id: aws.ToString(v.VersionId)})
			}
		}
		for _, m := range page.DeleteMarkers {
			if aws.ToString(m.Key) == key {
				out = append(out, objectVersion{id: aws.ToString(m.VersionId), marker: true})
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return out, nil
		}
		in.KeyMarker, in.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
}

func (r *Retention) listPage(ctx context.Context, in *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	page, err := r.client.ListObjectVersions(ctx, in)
	return page, classify(err)
}

func (r *Retention) deleteVersion(ctx context.Context, bucket, key, versionID string) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	_, err := r.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key, VersionId: &versionID})
	if err := classify(err); err != nil && !errors.Is(err, port.ErrObjectMissing) {
		return err
	}
	return nil
}

func (r *Retention) DeleteDocumentObject(ctx context.Context, key string) error {
	versions, err := r.versions(ctx, r.documents, key)
	if err != nil {
		return err
	}
	for _, v := range versions {
		if err := r.deleteVersion(ctx, r.documents, key, v.id); err != nil {
			return err
		}
	}
	return nil
}

func (r *Retention) DeleteSealedObject(ctx context.Context, key string) (bool, error) {
	versions, err := r.versions(ctx, r.artifacts, key)
	if err != nil {
		return false, err
	}
	kept := false
	for _, v := range versions {
		locked, err := r.locked(ctx, key, v)
		if err != nil {
			return false, err
		}
		if locked {
			kept = true
			continue
		}
		if err := r.deleteVersion(ctx, r.artifacts, key, v.id); err != nil {
			return false, err
		}
	}
	return kept, nil
}

// locked reports whether a version still holds an object lock that has not ended. A delete marker carries none.
func (r *Retention) locked(ctx context.Context, key string, v objectVersion) (bool, error) {
	if v.marker {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	out, err := r.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &r.artifacts, Key: &key, VersionId: &v.id})
	if err := classify(err); err != nil {
		if errors.Is(err, port.ErrObjectMissing) {
			return false, nil
		}
		return false, err
	}
	until := aws.ToTime(out.ObjectLockRetainUntilDate)
	return out.ObjectLockMode != "" && until.After(r.now()), nil
}
