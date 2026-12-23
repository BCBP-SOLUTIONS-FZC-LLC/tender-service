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
	"strings"
	"testing"
	"testing/iotest"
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

func TestSealedObjectsAreListedByPrefixInKeyOrder(t *testing.T) {
	sealed := objectstore.NewSealed(s3Client, artifactBucket, objectstore.EveryCall(30*time.Second))
	ctx := context.Background()
	tenant := uuid.NewString()
	retain := time.Now().Add(time.Hour).UTC()
	var want []string
	for _, id := range []string{"a", "b", "c"} {
		key := "tenants/" + tenant + "/artifacts/" + id + "/sealed.pdf"
		require.NoError(t, sealed.PutSealed(ctx, key, []byte(id), retain, nil))
		want = append(want, key)
	}
	require.NoError(t, sealed.PutSealed(ctx, "tenants/"+tenant+"/submissions/a/record.json", []byte("r"), retain, nil))

	var got []string
	require.NoError(t, sealed.ListSealed(ctx, "tenants/"+tenant+"/artifacts/", func(o port.SealedObject) error {
		got = append(got, o.Key)
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(artifactBucket), Key: aws.String(o.Key)})
		require.NoError(t, err)
		assert.WithinDuration(t, *head.LastModified, o.ModifiedAt, time.Second, "the listing carries the store's modified time of the object")
		return nil
	}))
	assert.Equal(t, want, got, "only the objects under the prefix, in key order")

	stop := errors.New("stop")
	calls := 0
	err := sealed.ListSealed(ctx, "tenants/"+tenant+"/", func(port.SealedObject) error {
		calls++
		return stop
	})
	assert.ErrorIs(t, err, stop, "the callback ends the listing")
	assert.Equal(t, 1, calls)

	dead := objectstore.NewSealed(s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true}),
		artifactBucket, objectstore.EveryCall(time.Second))
	err = dead.ListSealed(ctx, "tenants/", func(port.SealedObject) error { return nil })
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
}

func TestSealedObjectCutShortWhileReadingIsUnavailable(t *testing.T) {
	store := &scriptedStore{answer: func(string, *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(io.MultiReader(strings.NewReader("%PDF"), iotest.ErrReader(errors.New("connection reset")))),
		}, nil
	}}
	sealed := objectstore.NewSealed(scriptedClient(store), artifactBucket, objectstore.EveryCall(30*time.Second))

	body, meta, err := sealed.GetSealed(context.Background(), "tenants/t/artifacts/a/sealed.pdf")
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code, "a half-read artifact is never returned")
	assert.Nil(t, body)
	assert.Nil(t, meta)
}

func TestSealedObjectLargerThanOneRangeIsReadBackWhole(t *testing.T) {
	sealed := objectstore.NewSealed(s3Client, artifactBucket, objectstore.EveryCall(60*time.Second))
	ctx := context.Background()
	key := "tenants/" + uuid.NewString() + "/artifacts/" + uuid.NewString() + "/native"
	body := bytes.Repeat([]byte("0123456789"), 900_000)
	require.NoError(t, sealed.PutSealed(ctx, key, body, time.Now().Add(time.Hour).UTC(), map[string]string{"key-version": "3"}))

	got, meta, err := sealed.GetSealed(ctx, key)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(body, got))
	assert.Equal(t, "3", meta["key-version"])

	empty := key + "-empty"
	require.NoError(t, sealed.PutSealed(ctx, empty, nil, time.Now().Add(time.Hour).UTC(), nil))
	got, _, err = sealed.GetSealed(ctx, empty)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestSealedObjectIsWrittenOnceUnderComplianceLock(t *testing.T) {
	sealed := objectstore.NewSealed(s3Client, artifactBucket, objectstore.EveryCall(30*time.Second))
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
		artifactBucket, objectstore.EveryCall(time.Second))
	err = dead.PutSealed(ctx, key, body, retain, nil)
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
}
