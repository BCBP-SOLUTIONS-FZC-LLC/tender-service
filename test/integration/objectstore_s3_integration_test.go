//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	"go.uber.org/mock/gomock"
)

func store() *objectstore.Store {
	return objectstore.New(s3Client, objectstore.Config{
		DocumentBucket: documentBucket, CallTimeout: 30 * time.Second, CopyTimeout: 60 * time.Second,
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

	recorded := func() map[string]string {
		out, err := s3Client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(documentBucket), Key: &key, VersionId: &info.VersionID})
		require.NoError(t, err)
		tags := map[string]string{}
		for _, tag := range out.TagSet {
			tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		return tags
	}
	assert.Equal(t, map[string]string{"recorded": "false"}, recorded(), "an upload starts unrecorded (§16.15)")
	require.NoError(t, s.MarkRecorded(ctx, key, info.VersionID))
	assert.Equal(t, map[string]string{"recorded": "true"}, recorded())
	assert.ErrorIs(t, s.MarkRecorded(ctx, key+"-missing", ""), port.ErrObjectMissing)

	url, err := s.PresignGet(ctx, key, info.VersionID, 15*time.Minute)
	require.NoError(t, err)
	resp, err := http.Get(url) //nolint:noctx // a test of the presigned link
	require.NoError(t, err)
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, body, got, "a presigned GET serves the stored version (§7.3.5 step 6)")
}

// documentsUploadSlot mints a slot for body through the Documents service over the real store.
func documentsUploadSlot(t *testing.T, body []byte) (documents.Slot, string) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, nil).AnyTimes()
	docs := documentsmocks.NewMockStore(ctrl)
	docs.EXPECT().LiveOriginal(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, documents.ErrNotFound).AnyTimes()
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, tenders, docs, store(), nil, nil, nil, nil)

	sum := sha256.Sum256(body)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	slots, err := svc.UploadURLs(context.Background(), id, uuid.New(), []documents.Upload{{
		ClientFileID: "boq.pdf", Name: "boq.pdf", SizeBytes: int64(len(body)), MediaType: "application/pdf", SHA256: hex.EncodeToString(sum[:]),
	}}, false)
	require.NoError(t, err)
	require.Len(t, slots, 1)
	return slots[0], documents.StagingKey(id.TenantID, slots[0].UploadID)
}

func TestUploadSlot_BytesOtherThanDeclared_AreRejectedByTheStore(t *testing.T) {
	body := []byte("bill of quantities " + uuid.NewString())
	cases := []struct {
		name  string
		bytes []byte
	}{
		{name: "same length, other bytes", bytes: append(append([]byte(nil), body[:len(body)-1]...), 'Z')},
		{name: "shorter", bytes: body[:len(body)-3]},
		{name: "longer", bytes: append(append([]byte(nil), body...), "extra"...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slot, key := documentsUploadSlot(t, body)
			send := func(b []byte) int {
				req, err := http.NewRequest(http.MethodPut, slot.URL, bytes.NewReader(b))
				require.NoError(t, err)
				for k, v := range slot.Headers {
					req.Header.Set(k, v)
				}
				req.ContentLength = int64(len(b))
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				_ = resp.Body.Close()
				return resp.StatusCode
			}

			assert.NotEqual(t, http.StatusOK, send(tc.bytes), "the store refuses bytes that differ from the declared hash and size")
			_, err := store().Head(context.Background(), key)
			assert.ErrorIs(t, err, port.ErrObjectMissing, "nothing is stored under the slot")
			require.Equal(t, http.StatusOK, send(body), "the declared bytes still fit the same slot")
		})
	}
}

func TestPresignedPut_SignedHeaders_OmitHostAndKeepTheFirstValueOfEachOther(t *testing.T) {
	body := []byte("bill of quantities")
	key := "staging/tenants/" + uuid.NewString() + "/" + uuid.NewString()
	put, err := store().PresignPut(context.Background(), key, checksum(body), int64(len(body)), 15*time.Minute)
	require.NoError(t, err)

	u, err := url.Parse(put.URL)
	require.NoError(t, err)
	signed := strings.Split(u.Query().Get("X-Amz-SignedHeaders"), ";")
	require.Contains(t, signed, "host", "the host is signed, and left to the client to set")
	for k := range put.Headers {
		assert.NotEqual(t, "host", strings.ToLower(k))
	}
	for _, h := range signed {
		if h == "host" {
			continue
		}
		var found bool
		for k := range put.Headers {
			found = found || strings.EqualFold(k, h)
		}
		assert.True(t, found, "signed header %s is required of the client", h)
	}
	for k, v := range put.Headers {
		if strings.EqualFold(k, "x-amz-checksum-sha256") {
			assert.Equal(t, checksum(body), v)
		}
	}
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

func TestDeleteStagedRemovesEveryVersionAndMarkerOfTheKey(t *testing.T) {
	s, ctx := store(), context.Background()
	key := "staging/tenants/" + uuid.NewString() + "/" + uuid.NewString()
	put(t, documentBucket, key, nil)
	put(t, documentBucket, key, nil)
	_, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(documentBucket), Key: aws.String(key)})
	require.NoError(t, err)
	put(t, documentBucket, key+"-other", nil)
	require.Equal(t, 3, versionsOf(t, documentBucket, key), "two versions and a delete marker")

	require.NoError(t, s.DeleteStaged(ctx, key))
	assert.Zero(t, versionsOf(t, documentBucket, key), "no plain bytes stay readable (§7.2.19 step 7)")
	assert.Equal(t, 1, versionsOf(t, documentBucket, key+"-other"), "a longer key stays")
	require.NoError(t, s.DeleteStaged(ctx, key), "a key already gone counts as deleted")
}

func TestUploadedPartsCarryTheirChecksumsAndTheObjectItsMetadata(t *testing.T) {
	s, ctx := store(), context.Background()
	key := "tenants/" + uuid.NewString() + "/tenders/" + uuid.NewString() + "/documents/" + uuid.NewString()
	id, err := s.StartUpload(ctx, key, map[string]string{"wrapped-data-key": "vault:v1:x"})
	require.NoError(t, err)
	part1, part2 := bytes.Repeat([]byte("a"), 5<<20), []byte("tail")
	require.NoError(t, s.UploadPart(ctx, key, id, 2, part2))
	require.NoError(t, s.UploadPart(ctx, key, id, 1, part1))

	parts, err := s.ListParts(ctx, key, id)
	require.NoError(t, err)
	assert.Equal(t, []port.UploadedPart{{Number: 1, SHA256: checksum(part1)}, {Number: 2, SHA256: checksum(part2)}}, parts,
		"the listing is in part order with each part's SHA-256")

	version, err := s.CompleteUpload(ctx, key, id)
	require.NoError(t, err)
	info, err := s.Head(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, version, info.VersionID)
	assert.Equal(t, int64(len(part1)+len(part2)), info.Size)
	assert.Equal(t, "vault:v1:x", info.Metadata["wrapped-data-key"], "the head reads the upload's metadata")

	_, err = s.ListParts(ctx, key, id)
	assert.ErrorIs(t, err, port.ErrObjectMissing, "a completed upload has no parts to list")
}

func TestAbortUploadLeavesNoIncompleteUpload(t *testing.T) {
	s, ctx := store(), context.Background()
	key := "tenants/" + uuid.NewString() + "/export/part-0001.zip"
	id, err := s.StartUpload(ctx, key, nil)
	require.NoError(t, err)
	require.NoError(t, s.UploadPart(ctx, key, id, 1, bytes.Repeat([]byte("a"), 5<<20)))
	uploads := func() int {
		out, err := s3Client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(documentBucket), Prefix: aws.String(key)})
		require.NoError(t, err)
		return len(out.Uploads)
	}
	require.Equal(t, 1, uploads(), "the upload is incomplete before the abort")

	require.NoError(t, s.AbortUpload(ctx, key, id))
	assert.Zero(t, uploads(), "no incomplete upload stays")
	require.NoError(t, s.AbortUpload(ctx, key, id), "an upload already gone counts as aborted")
	_, err = s.CompleteUpload(ctx, key, id)
	assert.Error(t, err, "an aborted upload cannot be completed")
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
		{"delete", failEverything, func(s *objectstore.Store) error { return s.Delete(ctx, "k", "v1") }},
		{"listing the staged versions", failEverything, func(s *objectstore.Store) error { return s.DeleteStaged(ctx, "k") }},
		{"start upload", failEverything, func(s *objectstore.Store) error { _, err := s.StartUpload(ctx, "k", nil); return err }},
		{"abort upload", failEverything, func(s *objectstore.Store) error { return s.AbortUpload(ctx, "k", "u") }},
		{"upload part", failEverything, func(s *objectstore.Store) error { return s.UploadPart(ctx, "k", "u", 1, []byte("x")) }},
		{"listing the parts", failEverything, func(s *objectstore.Store) error { _, err := s.ListParts(ctx, "k", "u"); return err }},
		{"listing the parts to complete", failEverything, func(s *objectstore.Store) error { _, err := s.CompleteUpload(ctx, "k", "u"); return err }},
		{"completing the upload", failTheCompletion, func(s *objectstore.Store) error { _, err := s.CompleteUpload(ctx, "k", "u"); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &scriptedStore{answer: func(_ string, r *http.Request) (*http.Response, error) { return tc.answer(r), nil }}
			s := objectstore.New(scriptedClient(store), objectstore.Config{
				DocumentBucket: documentBucket, CallTimeout: 30 * time.Second, CopyTimeout: 30 * time.Second,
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
