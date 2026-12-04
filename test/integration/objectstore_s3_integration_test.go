//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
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

func store() *objectstore.Store {
	return objectstore.New(s3Client, objectstore.Config{
		DocumentBucket: documentBucket, IntakeBucket: intakeBucket, CallTimeout: 30 * time.Second, CopyTimeout: 60 * time.Second,
	})
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func TestPresignedPutRequiresTheDeclaredChecksum(t *testing.T) {
	s, ctx := store(), context.Background()
	body := []byte("bill of quantities")
	key := "staging/tenants/" + uuid.NewString() + "/" + uuid.NewString()
	put, err := s.PresignPut(ctx, key, checksum(body), int64(len(body)), 15*time.Minute)
	require.NoError(t, err)

	send := func(b []byte) int {
		req, err := http.NewRequest(http.MethodPut, put.URL, bytes.NewReader(b))
		require.NoError(t, err)
		for k, v := range put.Headers {
			req.Header.Set(k, v)
		}
		req.ContentLength = int64(len(b))
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.NotEqual(t, http.StatusOK, send([]byte("bill of quantitieZ")), "other bytes fail the checksum")
	require.Equal(t, http.StatusOK, send(body))

	info, err := s.Head(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(len(body)), info.Size)
	assert.Equal(t, checksum(body), info.SHA256, "HEAD reports the stored checksum (§16.15)")

	_, err = s.Head(ctx, key+"-missing")
	assert.ErrorIs(t, err, port.ErrObjectMissing)

	url, err := s.PresignGet(ctx, key, info.VersionID, 15*time.Minute)
	require.NoError(t, err)
	resp, err := http.Get(url) //nolint:noctx // a test of the presigned link
	require.NoError(t, err)
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, body, got, "a presigned GET serves the stored version (§7.3.5 step 6)")
}

func TestMultipartUploadCopyGetAndDelete(t *testing.T) {
	s, ctx := store(), context.Background()
	key := "tenants/" + uuid.NewString() + "/tenders/" + uuid.NewString() + "/documents/" + uuid.NewString()
	id, err := s.StartUpload(ctx, key, map[string]string{"wrapped-data-key": "vault:v1:x"})
	require.NoError(t, err)
	part1 := bytes.Repeat([]byte("a"), 5<<20)
	require.NoError(t, s.UploadPart(ctx, key, id, 1, part1))
	require.NoError(t, s.UploadPart(ctx, key, id, 2, []byte("tail")))
	version, err := s.CompleteUpload(ctx, key, id)
	require.NoError(t, err)
	require.NotEmpty(t, version, "the document bucket is versioned")

	r, err := s.Get(ctx, key, version)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	_ = r.Close()
	assert.Equal(t, append(part1, []byte("tail")...), got)
	span, err := s.GetRange(ctx, key, version, 5<<20-2, 4)
	require.NoError(t, err)
	assert.Equal(t, []byte("aata"), span, "a range read crosses the parts")

	moved := key + "-moved"
	info, err := s.Copy(ctx, key, version, moved)
	require.NoError(t, err)
	require.NotEmpty(t, info.VersionID)

	require.NoError(t, s.Delete(ctx, key, version))
	require.NoError(t, s.Delete(ctx, key, version), "a version already gone counts as deleted")
	_, err = s.Get(ctx, key, version)
	assert.ErrorIs(t, err, port.ErrObjectMissing)
}

func TestCopyFromIntake(t *testing.T) {
	s, ctx := store(), context.Background()
	intakeKey := "mail/" + uuid.NewString()
	_, err := s3Client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(intakeBucket), Key: aws.String(intakeKey), Body: bytes.NewReader([]byte("attachment"))})
	require.NoError(t, err)
	key := "staging/tenants/" + uuid.NewString() + "/" + uuid.NewString()
	_, err = s.CopyFromIntake(ctx, intakeKey, key)
	require.NoError(t, err)
	info, err := s.Head(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, int64(len("attachment")), info.Size)
}

func TestUnreachableStoreIsUnavailable(t *testing.T) {
	dead := objectstore.New(s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true,
		Credentials: s3Client.Options().Credentials, RetryMaxAttempts: 1}),
		objectstore.Config{DocumentBucket: documentBucket, CallTimeout: time.Second, CopyTimeout: time.Second})
	_, err := dead.Head(context.Background(), "x")
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
}
