//go:build integration

package integration

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.RetentionObjects = (*objectstore.Retention)(nil)

// versionsOf counts the versions and delete markers of exactly this key.
func versionsOf(t *testing.T, bucket, key string) int {
	t.Helper()
	out, err := s3Client.ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
	require.NoError(t, err)
	n := 0
	for _, v := range out.Versions {
		if aws.ToString(v.Key) == key {
			n++
		}
	}
	for _, m := range out.DeleteMarkers {
		if aws.ToString(m.Key) == key {
			n++
		}
	}
	return n
}

func put(t *testing.T, bucket, key string, lock *time.Time) {
	t.Helper()
	in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader([]byte("body"))}
	if lock != nil {
		in.ObjectLockMode, in.ObjectLockRetainUntilDate = types.ObjectLockModeCompliance, lock
	}
	_, err := s3Client.PutObject(context.Background(), in)
	require.NoError(t, err)
}

func TestRetentionDeletesEveryVersionOfADocumentObject(t *testing.T) {
	ctx := context.Background()
	r := objectstore.NewRetention(s3Client, documentBucket, artifactBucket, 30*time.Second)
	key := "tenants/" + uuid.NewString() + "/tenders/" + uuid.NewString() + "/documents/" + uuid.NewString()
	other := key + "-other"
	put(t, documentBucket, key, nil)
	put(t, documentBucket, key, nil)
	put(t, documentBucket, other, nil)
	_, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(documentBucket), Key: aws.String(key)})
	require.NoError(t, err)
	require.Equal(t, 3, versionsOf(t, documentBucket, key), "two versions and a delete marker")

	require.NoError(t, r.DeleteDocumentObject(ctx, key))
	assert.Zero(t, versionsOf(t, documentBucket, key), "every version and marker of the key is gone")
	assert.Equal(t, 1, versionsOf(t, documentBucket, other), "a key that only starts with the same text stays")
	assert.NoError(t, r.DeleteDocumentObject(ctx, key), "deleting an absent object counts as done")
}

func TestRetentionKeepsASealedObjectUnderItsLock(t *testing.T) {
	ctx := context.Background()
	r := objectstore.NewRetention(s3Client, documentBucket, artifactBucket, 30*time.Second)
	prefix := "tenants/" + uuid.NewString() + "/artifacts/" + uuid.NewString()
	locked, unlocked, ending := prefix+"/sealed.pdf", prefix+"/native", prefix+"/ending"
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	soon := time.Now().Add(3 * time.Second).UTC().Truncate(time.Second)
	put(t, artifactBucket, locked, &until)
	put(t, artifactBucket, unlocked, nil)
	put(t, artifactBucket, ending, &soon)

	kept, err := r.DeleteSealedObject(ctx, locked)
	require.NoError(t, err)
	assert.True(t, kept, "a version under a lock that has not ended stays")
	assert.Equal(t, 1, versionsOf(t, artifactBucket, locked))

	kept, err = r.DeleteSealedObject(ctx, unlocked)
	require.NoError(t, err)
	assert.False(t, kept)
	assert.Zero(t, versionsOf(t, artifactBucket, unlocked), "an object with no lock goes")

	kept, err = r.DeleteSealedObject(ctx, prefix+"/absent")
	require.NoError(t, err)
	assert.False(t, kept, "an absent object counts as done")

	require.Eventually(t, func() bool {
		kept, err := r.DeleteSealedObject(ctx, ending)
		return err == nil && !kept
	}, 30*time.Second, 250*time.Millisecond, "the object goes once its lock has ended")
	assert.Zero(t, versionsOf(t, artifactBucket, ending))
}
