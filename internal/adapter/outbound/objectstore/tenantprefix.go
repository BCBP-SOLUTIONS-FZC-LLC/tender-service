package objectstore

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.TenantObjects = (*Retention)(nil)

// DeleteDocumentPrefix deletes every version and delete marker under a key prefix of the document bucket (LLD §19.6
// destruction step 5).
func (r *Retention) DeleteDocumentPrefix(ctx context.Context, prefix string) error {
	_, err := r.deletePrefix(ctx, r.documents, prefix, false)
	return err
}

// DeleteSealedPrefix deletes every version under a key prefix of the artifact bucket, leaving the versions whose object lock
// has not ended; the bucket's lifecycle rule removes those once it has.
func (r *Retention) DeleteSealedPrefix(ctx context.Context, prefix string) (bool, error) {
	return r.deletePrefix(ctx, r.artifacts, prefix, true)
}

// deletePrefix lists a page, deletes what it can of it and moves to the next page, so a tenant with many objects is never held
// in memory. The delete leaves the keys after the markers where they were, so paging goes on undisturbed.
func (r *Retention) deletePrefix(ctx context.Context, bucket, prefix string, honourLock bool) (kept bool, err error) {
	in := &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &prefix}
	for {
		page, err := r.listPage(ctx, in)
		if err != nil {
			return false, err
		}
		for _, v := range page.Versions {
			key, id := aws.ToString(v.Key), aws.ToString(v.VersionId)
			if honourLock {
				locked, err := r.locked(ctx, key, objectVersion{id: id})
				if err != nil {
					return false, err
				}
				if locked {
					kept = true
					continue
				}
			}
			if err := r.deleteVersion(ctx, bucket, key, id); err != nil {
				return false, err
			}
		}
		for _, m := range page.DeleteMarkers {
			if err := r.deleteVersion(ctx, bucket, aws.ToString(m.Key), aws.ToString(m.VersionId)); err != nil {
				return false, err
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return kept, nil
		}
		in.KeyMarker, in.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
}
