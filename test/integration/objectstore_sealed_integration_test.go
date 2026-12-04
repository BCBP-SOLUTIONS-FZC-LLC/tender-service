//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestSealedObjectIsWrittenOnceUnderComplianceLock(t *testing.T) {
	sealed := objectstore.NewSealed(s3Client, artifactBucket, 30*time.Second)
	ctx := context.Background()
	key := "tenants/" + uuid.NewString() + "/artifacts/" + uuid.NewString() + "/sealed.pdf"
	body := []byte("%PDF-1.7 sealed")
	retain := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)

	require.NoError(t, sealed.PutSealed(ctx, key, body, retain, map[string]string{"tender-id": "t1", "key-version": "3"}))
	err := sealed.PutSealed(ctx, key, []byte("other"), retain, nil)
	assert.ErrorIs(t, err, port.ErrObjectExists, "a conditional put refuses an existing object (§7.4.13 step 14)")

	got, meta, err := sealed.GetSealed(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, body, got)
	assert.Equal(t, "t1", meta["tender-id"])

	info, err := sealed.HeadSealed(ctx, key)
	require.NoError(t, err)
	sum := sha256.Sum256(body)
	assert.Equal(t, base64.StdEncoding.EncodeToString(sum[:]), info.SHA256, "the stored checksum (§7.4.14 step 10)")
	assert.True(t, info.Compliance, "compliance mode")
	assert.True(t, info.RetainUntil.Equal(retain), "retained until %v, got %v", retain, info.RetainUntil)
	assert.Equal(t, "3", info.Metadata["key-version"])

	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(artifactBucket), Key: aws.String(key)})
	require.NoError(t, err)
	_, err = s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(artifactBucket), Key: aws.String(key), VersionId: head.VersionId})
	assert.Error(t, err, "a locked version cannot be deleted")

	_, _, err = sealed.GetSealed(ctx, key+".missing")
	assert.ErrorIs(t, err, port.ErrObjectMissing)
	_, err = sealed.HeadSealed(ctx, key+".missing")
	assert.ErrorIs(t, err, port.ErrObjectMissing)

	dead := objectstore.NewSealed(s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true}),
		artifactBucket, time.Second)
	err = dead.PutSealed(ctx, key, body, retain, nil)
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
}
