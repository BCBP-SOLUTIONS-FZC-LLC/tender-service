//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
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

func TestStoreAnswersObjectStoreUnavailableForEachFailedCall(t *testing.T) {
	const emptyParts = `<?xml version="1.0" encoding="UTF-8"?><ListPartsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
		`<Bucket>documents</Bucket><Key>k</Key><UploadId>u</UploadId><IsTruncated>false</IsTruncated></ListPartsResult>`
	ctx := context.Background()
	failEverything := func(*http.Request) *http.Response { return xmlAnswer(http.StatusInternalServerError, storeFailure) }
	failTheCompletion := func(r *http.Request) *http.Response {
		if r.Method == http.MethodGet {
			return xmlAnswer(http.StatusOK, emptyParts)
		}
		return xmlAnswer(http.StatusInternalServerError, storeFailure)
	}
	cases := []struct {
		name   string
		answer func(*http.Request) *http.Response
		run    func(s *objectstore.Store) error
	}{
		{"head", failEverything, func(s *objectstore.Store) error { _, err := s.Head(ctx, "k"); return err }},
		{"get", failEverything, func(s *objectstore.Store) error { _, err := s.Get(ctx, "k", ""); return err }},
		{"range read", failEverything, func(s *objectstore.Store) error { _, err := s.GetRange(ctx, "k", "v1", 0, 4); return err }},
		{"copy", failEverything, func(s *objectstore.Store) error { _, err := s.Copy(ctx, "k", "v1", "k2"); return err }},
		{"copy from intake", failEverything, func(s *objectstore.Store) error { _, err := s.CopyFromIntake(ctx, "i", "k2"); return err }},
		{"delete", failEverything, func(s *objectstore.Store) error { return s.Delete(ctx, "k", "v1") }},
		{"start upload", failEverything, func(s *objectstore.Store) error { _, err := s.StartUpload(ctx, "k", nil); return err }},
		{"upload part", failEverything, func(s *objectstore.Store) error { return s.UploadPart(ctx, "k", "u", 1, []byte("x")) }},
		{"listing the parts to complete", failEverything, func(s *objectstore.Store) error { _, err := s.CompleteUpload(ctx, "k", "u"); return err }},
		{"completing the upload", failTheCompletion, func(s *objectstore.Store) error { _, err := s.CompleteUpload(ctx, "k", "u"); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &scriptedStore{answer: func(_ string, r *http.Request) (*http.Response, error) { return tc.answer(r), nil }}
			s := objectstore.New(scriptedClient(store), objectstore.Config{
				DocumentBucket: documentBucket, IntakeBucket: intakeBucket, CallTimeout: 30 * time.Second, CopyTimeout: 30 * time.Second,
			})
			err := tc.run(s)
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
			assert.NotErrorIs(t, err, port.ErrObjectMissing)
		})
	}
}

func TestStoreTreatsAnyNotFoundAnswerAsAMissingObject(t *testing.T) {
	store := &scriptedStore{answer: func(string, *http.Request) (*http.Response, error) {
		return xmlAnswer(http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>Gone</Code><Message>gone</Message></Error>`), nil
	}}
	s := objectstore.New(scriptedClient(store), objectstore.Config{DocumentBucket: documentBucket, CallTimeout: 30 * time.Second})
	_, err := s.Get(context.Background(), "k", "")
	assert.ErrorIs(t, err, port.ErrObjectMissing, "a 404 under a code the adapter does not know is still a missing object")
}

func TestPresigningWithoutCredentialsIsUnavailable(t *testing.T) {
	client := s3.New(s3.Options{
		Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("no credentials")
		}),
	})
	s := objectstore.New(client, objectstore.Config{DocumentBucket: documentBucket})
	ctx := context.Background()

	_, err := s.PresignPut(ctx, "k", checksum([]byte("x")), 1, time.Minute)
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)

	url, err := s.PresignGet(ctx, "k", "", time.Minute)
	e, ok = errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
	assert.Empty(t, url, "no link is issued")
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
