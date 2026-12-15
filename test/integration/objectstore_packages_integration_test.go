//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// pkgPattern is a deterministic stream of n bytes, so a large body is checked by its length and hash without being held.
type pkgPattern struct{ n, pos int64 }

func (p *pkgPattern) Read(b []byte) (int, error) {
	if p.pos >= p.n {
		return 0, io.EOF
	}
	k := int(min(int64(len(b)), p.n-p.pos))
	for i := 0; i < k; i++ {
		at := p.pos + int64(i)
		b[i] = byte(at*7 + at>>10)
	}
	p.pos += int64(k)
	return k, nil
}

func pkgPatternSum(n int64) string {
	h := sha256.New()
	_, _ = io.Copy(h, &pkgPattern{n: n})
	return hex.EncodeToString(h.Sum(nil))
}

func pkgKey(tenant string) string {
	return "tenants/" + tenant + "/packages/" + uuid.NewString() + "/archive.zip"
}

func pkgDead() *objectstore.Packages {
	return objectstore.NewPackages(s3.New(s3.Options{Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true}),
		artifactBucket, time.Second)
}

func TestPackagesPutIfAbsentSingleWritesOnceAndReadsBack(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 30*time.Second)
	ctx := context.Background()
	key := pkgKey(uuid.NewString())
	body := []byte("PK-archive-bytes-0123456789")

	require.NoError(t, packages.PutIfAbsent(ctx, key, bytes.NewReader(body), int64(len(body)), map[string]string{"wrapped-data-key": "w1", "plain-hash": "h1"}))
	err := packages.PutIfAbsent(ctx, key, bytes.NewReader([]byte("other")), 5, nil)
	assert.ErrorIs(t, err, port.ErrObjectExists, "a second write of the key is refused")

	rc, meta, err := packages.Open(ctx, key)
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, body, got, "the first write is kept")
	assert.Equal(t, "w1", meta["wrapped-data-key"])
	assert.Equal(t, "h1", meta["plain-hash"])

	info, err := packages.Head(ctx, key)
	require.NoError(t, err)
	assert.EqualValues(t, len(body), info.Size)
	assert.Equal(t, "w1", info.Metadata["wrapped-data-key"])

	part, err := packages.ReadRange(ctx, key, 3, 7)
	require.NoError(t, err)
	assert.Equal(t, body[3:10], part)
}

func TestPackagesPutIfAbsentMultipartForABodyAbove32MiB(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 60*time.Second)
	ctx := context.Background()
	key := pkgKey(uuid.NewString())
	const size = 70<<20 + 12345

	require.NoError(t, packages.PutIfAbsent(ctx, key, &pkgPattern{n: size}, size, map[string]string{"plain-hash": "big"}))
	err := packages.PutIfAbsent(ctx, key, &pkgPattern{n: size}, size, nil)
	assert.ErrorIs(t, err, port.ErrObjectExists, "the completed upload is refused when the key is taken")

	info, err := packages.Head(ctx, key)
	require.NoError(t, err)
	assert.EqualValues(t, size, info.Size)
	assert.Equal(t, "big", info.Metadata["plain-hash"], "the metadata is set on the multipart object")

	rc, _, err := packages.Open(ctx, key)
	require.NoError(t, err)
	h := sha256.New()
	n, err := io.Copy(h, rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.EqualValues(t, size, n)
	assert.Equal(t, pkgPatternSum(size), hex.EncodeToString(h.Sum(nil)), "the parts are joined in order")

	across, err := packages.ReadRange(ctx, key, 32<<20-5, 10)
	require.NoError(t, err)
	want := make([]byte, 32<<20+5)
	_, err = io.ReadFull(&pkgPattern{n: size}, want)
	require.NoError(t, err)
	assert.Equal(t, want[32<<20-5:], across, "a range across a part boundary")
}

func TestPackagesPutIfAbsentOfAnExactPartMultipleIsOneFullPart(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 60*time.Second)
	ctx := context.Background()
	key := pkgKey(uuid.NewString())
	const size = 32 << 20

	require.NoError(t, packages.PutIfAbsent(ctx, key, &pkgPattern{n: size}, size, nil))

	info, err := packages.Head(ctx, key)
	require.NoError(t, err)
	assert.EqualValues(t, size, info.Size)
}

func TestPackagesMissingKeyIsObjectMissing(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 30*time.Second)
	ctx := context.Background()
	key := pkgKey(uuid.NewString())

	_, _, err := packages.Open(ctx, key)
	assert.ErrorIs(t, err, port.ErrObjectMissing)
	_, err = packages.ReadRange(ctx, key, 0, 4)
	assert.ErrorIs(t, err, port.ErrObjectMissing)
	_, err = packages.Head(ctx, key)
	assert.ErrorIs(t, err, port.ErrObjectMissing)
	err = packages.LockUntil(ctx, key, time.Now().Add(time.Hour))
	assert.ErrorIs(t, err, port.ErrObjectMissing)
}

func TestPackagesDeleteVersionRemovesTheVersionAndToleratesAMissingKey(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 30*time.Second)
	ctx := context.Background()
	key := pkgKey(uuid.NewString())
	require.NoError(t, packages.PutIfAbsent(ctx, key, bytes.NewReader([]byte("x")), 1, nil))
	info, err := packages.Head(ctx, key)
	require.NoError(t, err)
	require.NotEmpty(t, info.VersionID, "the artifact bucket is versioned")

	require.NoError(t, packages.DeleteVersion(ctx, key, info.VersionID))

	_, err = packages.Head(ctx, key)
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the only version is gone")
	assert.NoError(t, packages.DeleteVersion(ctx, key, info.VersionID), "a version that is already gone is not an error")
	assert.NoError(t, packages.DeleteVersion(ctx, pkgKey(uuid.NewString()), ""), "a key that was never written is not an error")
	require.NoError(t, packages.PutIfAbsent(ctx, key, bytes.NewReader([]byte("y")), 1, nil), "the key is free to write again")
}

func TestPackagesLockUntilHoldsTheObjectInComplianceMode(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 30*time.Second)
	ctx := context.Background()
	key := pkgKey(uuid.NewString())
	require.NoError(t, packages.PutIfAbsent(ctx, key, bytes.NewReader([]byte("locked archive")), 14, nil))
	until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)

	require.NoError(t, packages.LockUntil(ctx, key, until))

	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(artifactBucket), Key: aws.String(key)})
	require.NoError(t, err)
	assert.Equal(t, types.ObjectLockModeCompliance, head.ObjectLockMode)
	require.NotNil(t, head.ObjectLockRetainUntilDate)
	assert.True(t, head.ObjectLockRetainUntilDate.Equal(until), "retained until %v, got %v", until, *head.ObjectLockRetainUntilDate)
	info, err := packages.Head(ctx, key)
	require.NoError(t, err)
	err = packages.DeleteVersion(ctx, key, info.VersionID)
	assert.Error(t, err, "a locked version cannot be deleted")
}

func TestPackagesUnreachableStoreIsObjectStoreUnavailable(t *testing.T) {
	dead := pkgDead()
	ctx := context.Background()
	calls := map[string]func() error{
		"put":    func() error { return dead.PutIfAbsent(ctx, "k", bytes.NewReader([]byte("x")), 1, nil) },
		"open":   func() error { _, _, err := dead.Open(ctx, "k"); return err },
		"range":  func() error { _, err := dead.ReadRange(ctx, "k", 0, 1); return err },
		"head":   func() error { _, err := dead.Head(ctx, "k"); return err },
		"delete": func() error { return dead.DeleteVersion(ctx, "k", "v") },
		"lock":   func() error { return dead.LockUntil(ctx, "k", time.Now().Add(time.Hour)) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			e, ok := errcode.As(call())
			require.True(t, ok)
			assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
		})
	}
}

func TestPackagesBodyThatFailsWhileReadingIsUnavailable(t *testing.T) {
	packages := objectstore.NewPackages(s3Client, artifactBucket, 30*time.Second)
	key := pkgKey(uuid.NewString())

	err := packages.PutIfAbsent(context.Background(), key, io.MultiReader(bytes.NewReader([]byte("abc")), failingReader{}), 10, nil)

	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
	_, err = packages.Head(context.Background(), key)
	assert.ErrorIs(t, err, port.ErrObjectMissing, "nothing was stored")
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }
