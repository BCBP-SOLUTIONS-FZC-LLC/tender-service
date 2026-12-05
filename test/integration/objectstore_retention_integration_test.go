//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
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
	locked, unlocked := prefix+"/sealed.pdf", prefix+"/native"
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	put(t, artifactBucket, locked, &until)
	put(t, artifactBucket, unlocked, nil)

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
}

func TestRetentionDeletesFromTheRealStoreOnceTheLockHasEnded(t *testing.T) {
	ctx := context.Background()
	r := objectstore.NewRetention(s3Client, documentBucket, artifactBucket, 30*time.Second)
	key := "tenants/" + uuid.NewString() + "/artifacts/" + uuid.NewString() + "/ending"
	soon := time.Now().Add(3 * time.Second).UTC().Truncate(time.Second)
	put(t, artifactBucket, key, &soon)

	require.Eventually(t, func() bool {
		kept, err := r.DeleteSealedObject(ctx, key)
		return err == nil && !kept
	}, 60*time.Second, 250*time.Millisecond, "the store releases the object once its lock has ended")
	assert.Zero(t, versionsOf(t, artifactBucket, key))
}

func TestRetentionDeletesASealedVersionOnceItsLockHasEnded(t *testing.T) {
	const key = "tenants/t/tenders/x/artifacts/a/sealed.pdf"
	cases := []struct {
		name      string
		until     string
		wantKept  bool
		wantCalls []string
	}{
		{"a lock that ended", "2000-01-01T00:00:00Z", false, []string{"list", "head", "delete", "head", "delete"}},
		{"a lock that has not ended", "2999-01-01T00:00:00Z", true, []string{"list", "head", "head"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &scriptedStore{}
			store.answer = func(name string, _ *http.Request) (*http.Response, error) {
				switch name {
				case "list":
					return xmlAnswer(http.StatusOK, twoVersions(key)), nil
				case "head":
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{
						"X-Amz-Object-Lock-Mode":              {"COMPLIANCE"},
						"X-Amz-Object-Lock-Retain-Until-Date": {tc.until},
					}}, nil
				}
				return noContent(), nil
			}
			kept, err := objectstore.NewRetention(scriptedClient(store), "documents", "artifacts", 30*time.Second).
				DeleteSealedObject(context.Background(), key)
			require.NoError(t, err)
			assert.Equal(t, tc.wantKept, kept)
			assert.Equal(t, tc.wantCalls, store.made(), "a version under a lock is not deleted")
		})
	}
}

func TestRetentionOfTheReplicaBucketsDeletesThereAndLeavesThePrimaryBuckets(t *testing.T) {
	ctx := context.Background()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	replicaDocuments, replicaArtifacts := "replica-documents-"+suffix, "replica-artifacts-"+suffix
	for _, b := range []string{replicaDocuments, replicaArtifacts} {
		_, err := s3Client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b), ObjectLockEnabledForBucket: aws.Bool(true)})
		require.NoError(t, err)
	}
	replica := objectstore.NewRetention(s3Client, replicaDocuments, replicaArtifacts, 30*time.Second)
	prefix := "tenants/" + uuid.NewString() + "/tenders/" + uuid.NewString()
	document, sealed := prefix+"/documents/d", prefix+"/artifacts/sealed.pdf"
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	put(t, documentBucket, document, nil)
	put(t, replicaDocuments, document, nil)
	put(t, artifactBucket, sealed, nil)
	put(t, replicaArtifacts, sealed, nil)
	lockedKey := prefix + "/artifacts/locked.pdf"
	put(t, replicaArtifacts, lockedKey, &until)

	require.NoError(t, replica.DeleteDocumentObject(ctx, document))
	kept, err := replica.DeleteSealedObject(ctx, sealed)
	require.NoError(t, err)
	assert.False(t, kept)
	assert.Zero(t, versionsOf(t, replicaDocuments, document), "the document is gone from the replica bucket")
	assert.Zero(t, versionsOf(t, replicaArtifacts, sealed), "the sealed object is gone from the replica bucket")
	assert.Equal(t, 1, versionsOf(t, documentBucket, document), "the primary document bucket is not touched")
	assert.Equal(t, 1, versionsOf(t, artifactBucket, sealed), "the primary artifact bucket is not touched")

	kept, err = replica.DeleteSealedObject(ctx, lockedKey)
	require.NoError(t, err)
	assert.True(t, kept, "a sealed object under its lock stays in the replica too")
	assert.Equal(t, 1, versionsOf(t, replicaArtifacts, lockedKey))

	require.NoError(t, replica.DeleteDocumentObject(ctx, document), "an object the replica no longer holds counts as done")
	kept, err = replica.DeleteSealedObject(ctx, sealed)
	require.NoError(t, err)
	assert.False(t, kept)
}

// scriptedStore is the HTTP side of an S3 client that answers each call from a function: no network is involved, so a
// test chooses which call fails and which blocks until the client's own deadline ends it.
type scriptedStore struct {
	mu     sync.Mutex
	calls  []string
	answer func(call string, r *http.Request) (*http.Response, error)
}

// callOf names a request by what it asks of the store.
func callOf(r *http.Request) string {
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
		return "list"
	case r.Method == http.MethodHead:
		return "head"
	case r.Method == http.MethodDelete:
		return "delete"
	}
	return r.Method
}

func (s *scriptedStore) Do(r *http.Request) (*http.Response, error) {
	name := callOf(r)
	s.mu.Lock()
	s.calls = append(s.calls, name)
	s.mu.Unlock()
	return s.answer(name, r)
}

func (s *scriptedStore) made() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func xmlAnswer(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {"application/xml"}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

// twoVersions lists two versions of exactly the key a test asks for.
func twoVersions(key string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
		<Name>bucket</Name><Prefix>` + key + `</Prefix><IsTruncated>false</IsTruncated>
		<Version><Key>` + key + `</Key><VersionId>v1</VersionId><IsLatest>false</IsLatest></Version>
		<Version><Key>` + key + `</Key><VersionId>v2</VersionId><IsLatest>true</IsLatest></Version></ListVersionsResult>`
}

const storeFailure = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>store failure</Message></Error>`

func TestRetentionAnswersAnObjectStoreErrorWhenACallFailsOrTimesOut(t *testing.T) {
	const key = "tenants/t/tenders/x/documents/d"
	// timeout is the client's ceiling for one call: long enough for the calls that answer at once, and the end of a call
	// that blocks on its own context.
	const timeout = 500 * time.Millisecond
	// failing names the call the store fails, in the way fail answers: a refusal, or silence until the client gives up.
	refuse := func(string, *http.Request) (*http.Response, error) {
		return xmlAnswer(http.StatusInternalServerError, storeFailure), nil
	}
	hang := func(_ string, r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	cases := []struct {
		name string
		// run is the retention call made, and wantCalls the requests the store should have seen.
		run       func(r *objectstore.Retention) (kept bool, err error)
		failing   string
		fail      func(string, *http.Request) (*http.Response, error)
		wantCalls []string
	}{
		{"a document listing that fails", deleteDocs, "list", refuse, []string{"list"}},
		{"a document listing that times out", deleteDocs, "list", hang, []string{"list"}},
		{"a document delete that fails", deleteDocs, "delete", refuse, []string{"list", "delete"}},
		{"a document delete that times out", deleteDocs, "delete", hang, []string{"list", "delete"}},
		{"a sealed listing that fails", deleteSealed, "list", refuse, []string{"list"}},
		{"a sealed listing that times out", deleteSealed, "list", hang, []string{"list"}},
		{"a sealed head that fails", deleteSealed, "head", refuse, []string{"list", "head"}},
		{"a sealed head that times out", deleteSealed, "head", hang, []string{"list", "head"}},
		{"a sealed delete that fails", deleteSealed, "delete", refuse, []string{"list", "head", "delete"}},
		{"a sealed delete that times out", deleteSealed, "delete", hang, []string{"list", "head", "delete"}},
		{"no failing call: every version goes", deleteDocs, "", nil, []string{"list", "delete", "delete"}},
		{"no failing call: every unlocked sealed version goes", deleteSealed, "", nil, []string{"list", "head", "delete", "head", "delete"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &scriptedStore{}
			store.answer = func(name string, r *http.Request) (*http.Response, error) {
				if name == tc.failing {
					return tc.fail(name, r)
				}
				switch name {
				case "list":
					return xmlAnswer(http.StatusOK, twoVersions(key)), nil
				case "delete":
					return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}, nil
				default:
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
				}
			}
			client := s3.New(s3.Options{
				Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true, HTTPClient: store,
				Credentials: credentials.NewStaticCredentialsProvider("id", "secret", ""), Retryer: aws.NopRetryer{},
			})

			kept, err := tc.run(objectstore.NewRetention(client, "documents", "artifacts", timeout))
			assert.Equal(t, tc.wantCalls, store.made(), "a failed call ends the delete: nothing is deleted after it")
			assert.False(t, kept, "no version is reported kept under a lock")
			if tc.failing == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "the version is not reported deleted, so the Tender stays for the next run")
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
		})
	}
}

func deleteDocs(r *objectstore.Retention) (bool, error) {
	return false, r.DeleteDocumentObject(context.Background(), "tenants/t/tenders/x/documents/d")
}

func deleteSealed(r *objectstore.Retention) (bool, error) {
	return r.DeleteSealedObject(context.Background(), "tenants/t/tenders/x/documents/d")
}

// scriptedClient is an S3 client whose HTTP side is the store, without retries.
func scriptedClient(store *scriptedStore) *s3.Client {
	return s3.New(s3.Options{
		Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true, HTTPClient: store,
		Credentials: credentials.NewStaticCredentialsProvider("id", "secret", ""), Retryer: aws.NopRetryer{},
	})
}

func noContent() *http.Response {
	return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}
}

func TestRetentionReadsEveryPageOfVersions(t *testing.T) {
	const key = "tenants/t/tenders/x/documents/d"
	page := func(truncated bool, version, markers string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
			<Name>bucket</Name><Prefix>` + key + `</Prefix><IsTruncated>` + strconv.FormatBool(truncated) + `</IsTruncated>` + markers + `
			<Version><Key>` + key + `</Key><VersionId>` + version + `</VersionId><IsLatest>true</IsLatest></Version></ListVersionsResult>`
	}
	var mu sync.Mutex
	var markers [][2]string
	var deleted []string
	store := &scriptedStore{}
	store.answer = func(name string, r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "list":
			q := r.URL.Query()
			markers = append(markers, [2]string{q.Get("key-marker"), q.Get("version-id-marker")})
			if q.Get("key-marker") == "" {
				return xmlAnswer(http.StatusOK, page(true, "v1", `<NextKeyMarker>`+key+`</NextKeyMarker><NextVersionIdMarker>v1</NextVersionIdMarker>`)), nil
			}
			return xmlAnswer(http.StatusOK, page(false, "v2", "")), nil
		case "delete":
			deleted = append(deleted, r.URL.Query().Get("versionId"))
			return noContent(), nil
		}
		return nil, errors.New("unexpected " + name)
	}

	require.NoError(t, objectstore.NewRetention(scriptedClient(store), "documents", "artifacts", 30*time.Second).
		DeleteDocumentObject(context.Background(), key))
	assert.Equal(t, [][2]string{{"", ""}, {key, "v1"}}, markers, "the second page is read from the first page's markers")
	assert.Equal(t, []string{"v1", "v2"}, deleted, "the versions of both pages go")
}

func TestRetentionDeletesMarkersWithoutLookingForALockAndTreatsAGoneVersionAsUnlocked(t *testing.T) {
	const key = "tenants/t/tenders/x/artifacts/a/sealed.pdf"
	list := `<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
		<Name>bucket</Name><Prefix>` + key + `</Prefix><IsTruncated>false</IsTruncated>
		<Version><Key>` + key + `</Key><VersionId>v1</VersionId><IsLatest>false</IsLatest></Version>
		<DeleteMarker><Key>` + key + `</Key><VersionId>m1</VersionId><IsLatest>true</IsLatest></DeleteMarker></ListVersionsResult>`
	var mu sync.Mutex
	var headed, deleted []string
	store := &scriptedStore{}
	store.answer = func(name string, r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "list":
			return xmlAnswer(http.StatusOK, list), nil
		case "head":
			headed = append(headed, r.URL.Query().Get("versionId"))
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody}, nil
		case "delete":
			deleted = append(deleted, r.URL.Query().Get("versionId"))
			return noContent(), nil
		}
		return nil, errors.New("unexpected " + name)
	}

	kept, err := objectstore.NewRetention(scriptedClient(store), "documents", "artifacts", 30*time.Second).
		DeleteSealedObject(context.Background(), key)
	require.NoError(t, err)
	assert.False(t, kept, "nothing is under a lock")
	assert.Equal(t, []string{"v1"}, headed, "a delete marker carries no lock, so it is not read")
	assert.Equal(t, []string{"v1", "m1"}, deleted, "the version whose lock read answered not found goes, and so does the marker")
}
