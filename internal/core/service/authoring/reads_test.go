package authoring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

type fileReadRig struct {
	reads   *Reads
	tenders *lifecyclemocks.MockTenderAccess
	store   *authoringmocks.MockReadStore
	objects *mocks.MockObjectStore
	keys    *mocks.MockKeyService
	source  *datakey.Source
	id      identity.Identity
	tender  uuid.UUID
	version authoring.ContentVersion
	object  []byte
}

func newFileReadRig(t *testing.T, state authoring.ScanState, plain []byte) *fileReadRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &fileReadRig{
		objects: mocks.NewMockObjectStore(ctrl), keys: mocks.NewMockKeyService(ctrl), source: datakey.NewSource(t),
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, tender: uuid.New(),
	}
	bound := uuid.New()
	key := r.source.Key(bound)
	object, err := envelope.SealAll(key, plain)
	require.NoError(t, err)
	r.object = object
	sum := sha256.Sum256(plain)
	name, media, size, wrapped := "bond.pdf", "application/pdf", int64(len(plain)), string(key.Wrapped())
	section := authoring.Section{ID: uuid.New(), DeliverableID: uuid.New()}
	r.version = authoring.ContentVersion{ID: uuid.New(), TenantID: r.id.TenantID, SectionID: section.ID, ObjectKey: "tenants/t/content/v",
		ContentHash: hex.EncodeToString(sum[:]), FileName: &name, MediaType: &media, SizeBytes: &size, ScanState: state,
		WrappedDataKey: &wrapped, BoundVersionID: &bound}
	r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.id.TenantID, "content_version", bound, wrapped).Return(r.source.Unwrap(bound, key.Wrapped()), nil).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender}, nil).AnyTimes()
	store := authoringmocks.NewMockReadStore(ctrl)
	store.EXPECT().Section(gomock.Any(), r.id.TenantID, r.tender, section.ID).Return(section, nil).AnyTimes()
	store.EXPECT().Deliverable(gomock.Any(), r.id.TenantID, r.tender, section.DeliverableID).Return(authoring.Deliverable{}, nil).AnyTimes()
	store.EXPECT().LatestKTI(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil).AnyTimes()
	store.EXPECT().ContentVersion(gomock.Any(), r.id.TenantID, section.ID, r.version.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.ContentVersion, error) {
			return r.version, nil
		}).AnyTimes()
	r.tenders, r.store = tenders, store
	r.reads = NewReads(ReadsDeps{Store: store, Tenders: tenders, Objects: r.objects, Keys: r.keys})
	return r
}

func (r *fileReadRig) holds(object []byte, err error) {
	var body io.ReadCloser
	if err == nil {
		body = io.NopCloser(bytes.NewReader(object))
	}
	r.objects.EXPECT().Get(gomock.Any(), r.version.ObjectKey, "").Return(body, err)
}

func (r *fileReadRig) content() (FileContent, error) {
	return r.reads.Content(context.Background(), r.id, r.tender, r.version.SectionID, r.version.ID)
}

// §5.2.3.2.11.
func TestReadsContent(t *testing.T) {
	for name, plain := range map[string][]byte{"a file": []byte("the signed bond"), "an empty file": {}} {
		t.Run(name, func(t *testing.T) {
			r := newFileReadRig(t, authoring.ScanClean, plain)
			r.holds(r.object, nil)

			got, err := r.content()

			require.NoError(t, err)
			body, err := io.ReadAll(got.Body)
			require.NoError(t, err)
			require.NoError(t, got.Body.Close())
			assert.Equal(t, string(plain), string(body))
			assert.Equal(t, "application/pdf", got.MediaType)
			assert.Equal(t, "bond.pdf", got.Name)
			assert.EqualValues(t, len(plain), got.Size)
		})
		t.Run(name+" that was changed in the store is no answer", func(t *testing.T) {
			r := newFileReadRig(t, authoring.ScanClean, plain)
			changed := bytes.Clone(r.object)
			changed[0] ^= 1
			r.holds(changed, nil)

			_, err := r.content()

			assertCode(t, err, errcode.InternalError)
		})
	}
	for state, code := range map[authoring.ScanState]errcode.Code{
		authoring.ScanPending: errcode.DocumentScanPending, authoring.ScanInfected: errcode.DocumentBlocked,
	} {
		t.Run(string(state), func(t *testing.T) {
			r := newFileReadRig(t, state, []byte("x"))

			_, err := r.content()
			assertCode(t, err, code)

			_, err = r.reads.Version(context.Background(), r.id, r.tender, r.version.SectionID, r.version.ID)
			assertCode(t, err, code)
		})
	}
	t.Run("a Tender the caller may not see", func(t *testing.T) {
		r := newFileReadRig(t, authoring.ScanClean, []byte("x"))
		r.tender = uuid.New()
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).
			Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

		_, err := r.content()

		assertCode(t, err, errcode.TenderNotFound)
	})
	t.Run("a Section the Tender does not have", func(t *testing.T) {
		r := newFileReadRig(t, authoring.ScanClean, []byte("x"))
		r.version.SectionID = uuid.New()
		r.store.EXPECT().Section(gomock.Any(), r.id.TenantID, r.tender, r.version.SectionID).
			Return(authoring.Section{}, authoring.ErrNotFound)

		_, err := r.content()

		assertCode(t, err, errcode.SectionNotFound)
	})
	t.Run("a text version has no file", func(t *testing.T) {
		r := newFileReadRig(t, "", []byte("x"))
		r.version.FileName = nil

		_, err := r.content()

		assertCode(t, err, errcode.ContentVersionNotFound)
	})
	for name, failed := range map[string]error{"a missing object": port.ErrObjectMissing, "a store that does not answer": errors.New("down")} {
		t.Run(name, func(t *testing.T) {
			r := newFileReadRig(t, authoring.ScanClean, []byte("x"))
			r.holds(nil, failed)

			_, err := r.content()

			assertCode(t, err, errcode.ObjectStoreUnavailable)
		})
	}
	t.Run("the read of a clean file reads no object", func(t *testing.T) {
		r := newFileReadRig(t, authoring.ScanClean, []byte("x"))

		got, err := r.reads.Version(context.Background(), r.id, r.tender, r.version.SectionID, r.version.ID)

		require.NoError(t, err)
		assert.Nil(t, got.Content)
	})
}
