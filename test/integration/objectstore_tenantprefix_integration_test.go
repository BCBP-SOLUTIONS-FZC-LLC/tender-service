//go:build integration

package integration

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// versionsUnder counts every version and delete marker whose key starts with the prefix.
func versionsUnder(t *testing.T, bucket, prefix string) int {
	t.Helper()
	n := 0
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix)}
	for {
		out, err := s3Client.ListObjectVersions(context.Background(), in)
		require.NoError(t, err)
		n += len(out.Versions) + len(out.DeleteMarkers)
		if !aws.ToBool(out.IsTruncated) {
			return n
		}
		in.KeyMarker, in.VersionIdMarker = out.NextKeyMarker, out.NextVersionIdMarker
	}
}

func TestTenantPrefixDeleteRemovesEveryVersionUnderTheTenantOnly(t *testing.T) {
	ctx := context.Background()
	r := objectstore.NewRetention(s3Client, documentBucket, artifactBucket, 30*time.Second)
	tenant, neighbour := uuid.NewString(), uuid.NewString()
	prefix := "tenants/" + tenant + "/"
	for i := range 5 {
		key := prefix + "tenders/" + strconv.Itoa(i) + "/doc"
		put(t, documentBucket, key, nil)
		put(t, documentBucket, key, nil)
	}
	put(t, documentBucket, prefix+"export/part-0001.zip", nil)
	_, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(documentBucket), Key: aws.String(prefix + "tenders/0/doc")})
	require.NoError(t, err)
	put(t, documentBucket, "tenants/"+neighbour+"/tenders/x/doc", nil)
	require.Equal(t, 12, versionsUnder(t, documentBucket, prefix), "ten versions, the export part and a delete marker")

	require.NoError(t, r.DeleteDocumentPrefix(ctx, prefix))
	assert.Zero(t, versionsUnder(t, documentBucket, prefix))
	assert.Equal(t, 1, versionsUnder(t, documentBucket, "tenants/"+neighbour+"/"), "another tenant's objects stay")
	assert.NoError(t, r.DeleteDocumentPrefix(ctx, prefix), "an empty prefix counts as done")
}

func TestTenantPrefixDeleteClearsTheStagingPrefixOfTheTenantOnly(t *testing.T) {
	ctx := context.Background()
	r := objectstore.NewRetention(s3Client, documentBucket, artifactBucket, 30*time.Second)
	tenant, neighbour := uuid.New(), uuid.New()
	prefix := lifecycle.StagingPrefix(tenant)
	put(t, documentBucket, prefix+"a", nil)
	put(t, documentBucket, prefix+"a", nil)
	_, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(documentBucket), Key: aws.String(prefix + "a")})
	require.NoError(t, err)
	put(t, documentBucket, lifecycle.StagingPrefix(neighbour)+"a", nil)

	require.NoError(t, r.DeleteDocumentPrefix(ctx, prefix))
	assert.Zero(t, versionsUnder(t, documentBucket, prefix), "no plain bytes of the tenant stay (§19.6 step 5)")
	assert.Equal(t, 1, versionsUnder(t, documentBucket, lifecycle.StagingPrefix(neighbour)), "another tenant's uploads stay")
}

func TestTenantPrefixDeleteKeepsASealedVersionUnderItsLock(t *testing.T) {
	ctx := context.Background()
	r := objectstore.NewRetention(s3Client, documentBucket, artifactBucket, 30*time.Second)
	prefix := "tenants/" + uuid.NewString() + "/"
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	put(t, artifactBucket, prefix+"artifacts/a/sealed.pdf", &until)
	put(t, artifactBucket, prefix+"artifacts/a/native", nil)
	put(t, artifactBucket, prefix+"submissions/s", nil)

	kept, err := r.DeleteSealedPrefix(ctx, prefix)
	require.NoError(t, err)
	assert.True(t, kept, "the locked version stays")
	assert.Equal(t, 1, versionsUnder(t, artifactBucket, prefix), "only the locked version is left")
	assert.Equal(t, 1, versionsOf(t, artifactBucket, prefix+"artifacts/a/sealed.pdf"))

	kept, err = r.DeleteSealedPrefix(ctx, "tenants/"+uuid.NewString()+"/")
	require.NoError(t, err)
	assert.False(t, kept, "an absent prefix counts as done")
}
