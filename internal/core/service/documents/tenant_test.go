package documents

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type tenantFixture struct {
	docs     *Documents
	tenant   *docmocks.MockTenantStore
	store    *docmocks.MockStore
	objects  *mocks.MockObjectStore
	evidence *mocks.MockEvidenceLog
	outbox   *mocks.MockOutbox
	depts    *mocks.MockSystemDepartments
	id       identity.Identity
}

func newTenantFixture(t *testing.T) *tenantFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &tenantFixture{
		tenant: docmocks.NewMockTenantStore(ctrl), store: docmocks.NewMockStore(ctrl), objects: mocks.NewMockObjectStore(ctrl),
		evidence: mocks.NewMockEvidenceLog(ctrl), outbox: mocks.NewMockOutbox(ctrl), depts: mocks.NewMockSystemDepartments(ctrl),
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f.docs = New(Config{DocumentMaxBytes: 1000}, nil, f.store, f.objects, nil, f.evidence, f.outbox, write.NewRunner(tx, nil)).
		WithTenantDocuments(f.tenant, f.depts)
	f.id = identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
	return f
}

func upload(hash string) documents.Upload {
	return documents.Upload{ClientFileID: "c", Name: "cv.pdf", SizeBytes: 10, MediaType: "application/pdf", SHA256: hash}
}

var tenantHash = hex.EncodeToString(make([]byte, 32))

func TestTenantWriterRoles(t *testing.T) {
	dept := uuid.New()
	tests := []struct {
		name    string
		id      identity.Identity
		sys     access.SystemDepartments
		sysErr  error
		wantErr error
		wantRC  bool
	}{
		{"tenant admin", identity.Identity{Roles: []string{identity.RoleTenantAdmin}}, access.SystemDepartments{}, nil, nil, false},
		{"tenant owner", identity.Identity{Roles: []string{identity.RoleTenantOwner}}, access.SystemDepartments{}, nil, nil, false},
		{"approver of any department", identity.Identity{Departments: map[uuid.UUID]identity.Level{dept: identity.LevelApprover}}, access.SystemDepartments{}, nil, nil, false},
		{"procurement user", identity.Identity{Departments: map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}}, access.SystemDepartments{Procurement: dept}, nil, nil, true},
		{"reviewer elsewhere", identity.Identity{Departments: map[uuid.UUID]identity.Level{dept: identity.LevelReviewer}}, access.SystemDepartments{Procurement: uuid.New()}, nil, errcode.New(errcode.RoleInsufficient, ""), true},
		{"no standing", identity.Identity{}, access.SystemDepartments{}, nil, errcode.New(errcode.RoleInsufficient, ""), true},
		{"department lookup fails", identity.Identity{}, access.SystemDepartments{}, errors.New("catalog down"), errors.New("catalog down"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTenantFixture(t)
			if tt.wantRC {
				f.depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(tt.sys, tt.sysErr)
			}
			err := f.docs.tenantWriter(context.Background(), tt.id)
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr.Error())
		})
	}
	t.Run("a build with no department resolver admits only approvers and admins", func(t *testing.T) {
		err := (&Documents{}).tenantWriter(context.Background(), identity.Identity{})
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.RoleInsufficient, e.Code)
	})
}

func TestTenantUploadURLs(t *testing.T) {
	t.Run("a refused caller mints nothing", func(t *testing.T) {
		f := newTenantFixture(t)
		f.id.Roles = nil
		f.depts.EXPECT().Resolve(gomock.Any(), f.id.TenantID).Return(access.SystemDepartments{}, nil)
		_, err := f.docs.TenantUploadURLs(context.Background(), f.id, []documents.Upload{upload(tenantHash)})
		assert.ErrorIs(t, err, errcode.New(errcode.RoleInsufficient, ""))
	})
	t.Run("a slot names the live tenant-level original of the bytes", func(t *testing.T) {
		f := newTenantFixture(t)
		orig := documents.Version{ID: uuid.New()}
		f.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(10), presignTTL).Return(port.PresignedPut{URL: "u"}, nil)
		f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(orig, nil)
		slots, err := f.docs.TenantUploadURLs(context.Background(), f.id, []documents.Upload{upload(tenantHash)})
		require.NoError(t, err)
		require.Len(t, slots, 1)
		assert.Equal(t, &orig.ID, slots[0].DuplicateOfID)
	})
	t.Run("a batch over twenty files is refused", func(t *testing.T) {
		f := newTenantFixture(t)
		_, err := f.docs.TenantUploadURLs(context.Background(), f.id, make([]documents.Upload, documents.MaxBatch+1))
		assert.ErrorIs(t, err, errcode.New(errcode.UploadBatchTooLarge, ""))
	})
}

func TestTenantVersionReadHidesWhatIsNotTenantLevel(t *testing.T) {
	f := newTenantFixture(t)
	tenant, vid := uuid.New(), uuid.New()
	want := documents.TenantView{ID: vid, Purpose: documents.PurposeLibraryItem}
	f.tenant.EXPECT().TenantView(gomock.Any(), tenant, vid).Return(want, nil)
	got, err := f.docs.TenantVersion(context.Background(), tenant, vid)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	f.tenant.EXPECT().TenantView(gomock.Any(), tenant, vid).Return(documents.TenantView{}, documents.ErrNotFound)
	_, err = f.docs.TenantVersion(context.Background(), tenant, vid)
	assert.ErrorIs(t, err, errcode.New(errcode.DocumentNotFound, ""))

	down := errors.New("db down")
	f.tenant.EXPECT().TenantView(gomock.Any(), tenant, vid).Return(documents.TenantView{}, down)
	_, err = f.docs.TenantVersion(context.Background(), tenant, vid)
	assert.ErrorIs(t, err, down)
}

func tenantRecording(purpose string) documents.Recording {
	return documents.Recording{UploadID: uuid.New(), Purpose: purpose, Upload: upload(tenantHash)}
}

func stagedAs(f *tenantFixture, r documents.Recording) {
	sum, _ := hex.DecodeString(r.Upload.SHA256)
	f.objects.EXPECT().Head(gomock.Any(), documents.StagingKey(f.id.TenantID, r.UploadID)).Return(port.ObjectInfo{Size: r.Upload.SizeBytes, SHA256: b64(hex.EncodeToString(sum))}, nil)
}

func TestTenantRecordRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f *tenantFixture, r documents.Recording) []documents.Recording
		want  errcode.Code
	}{
		{"a caller with no standing", func(f *tenantFixture, r documents.Recording) []documents.Recording {
			f.id.Roles = nil
			f.depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil)
			return []documents.Recording{r}
		}, errcode.RoleInsufficient},
		{"a batch over twenty", func(f *tenantFixture, _ documents.Recording) []documents.Recording {
			return make([]documents.Recording, documents.MaxBatch+1)
		}, errcode.UploadBatchTooLarge},
		{"a file over the size limit", func(f *tenantFixture, r documents.Recording) []documents.Recording {
			r.Upload.SizeBytes = 5000
			return []documents.Recording{r}
		}, errcode.UploadTooLarge},
		{"a missing staging object", func(f *tenantFixture, r documents.Recording) []documents.Recording {
			f.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{}, port.ErrObjectMissing)
			return []documents.Recording{r}
		}, errcode.UploadObjectMissing},
		{"a staging object of other bytes", func(f *tenantFixture, r documents.Recording) []documents.Recording {
			f.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{Size: 11, SHA256: "x"}, nil)
			return []documents.Recording{r}
		}, errcode.UploadHashMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTenantFixture(t)
			items := tt.setup(f, tenantRecording(documents.PurposeLibraryItem))
			_, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, items)
			assert.ErrorIs(t, err, errcode.New(tt.want, ""))
		})
	}
}

func TestTenantRecordInsertsInTheTenantChain(t *testing.T) {
	r := tenantRecording(documents.PurposeVendorPrequalification)

	t.Run("a new version is inserted and appended to the tenant chain with no Tender", func(t *testing.T) {
		f := newTenantFixture(t)
		stagedAs(f, r)
		f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(documents.Version{}, documents.ErrNotFound)
		f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
			assert.True(t, v.TenantLevel)
			assert.Equal(t, documents.PurposeVendorPrequalification, *v.TenantPurpose)
			assert.Equal(t, documents.TenantObjectKey(f.id.TenantID, r.UploadID), v.ObjectKey)
			assert.Nil(t, v.TenderID)
			assert.Nil(t, v.DuplicateOfID)
			return v, true, nil
		})
		f.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
			assert.Equal(t, f.id.TenantID, d.ChainKey, "the tenant id is the chain")
			assert.Equal(t, documents.EntryReceived, d.EntryType)
			assert.NotContains(t, d.Payload, "tender_id")
			require.NoError(t, evidence.Validate(d))
			return evidence.Entry{}, nil
		})
		got, replayed, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{r})
		require.NoError(t, err)
		assert.False(t, replayed)
		require.Len(t, got, 1)
	})

	t.Run("a duplicate of an encrypted library_item original is announced at once with no Tender", func(t *testing.T) {
		f := newTenantFixture(t)
		lib := tenantRecording(documents.PurposeLibraryItem)
		stagedAs(f, lib)
		wrapped, kv, at, purpose := "vault:v1:k", 1, time.Now(), documents.PurposeLibraryItem
		orig := documents.Version{ID: uuid.New(), ObjectKey: "tenants/t/documents/o", WrappedDataKey: &wrapped, DataKeyVersion: &kv, EncryptedAt: &at, TenantPurpose: &purpose}
		f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(orig, nil)
		f.tenant.EXPECT().GetForUpdate(gomock.Any(), f.id.TenantID, orig.ID).Return(orig, nil)
		f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
			assert.Equal(t, &orig.ID, v.DuplicateOfID)
			assert.Equal(t, orig.ObjectKey, v.ObjectKey)
			require.NotNil(t, v.AnnouncedAt)
			v.TenantLevel = true
			return v, true, nil
		})
		f.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
			assert.Equal(t, documents.EntryDuplicate, d.EntryType)
			assert.Equal(t, orig.ID, d.Payload["duplicate_of_id"])
			return evidence.Entry{}, nil
		})
		f.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
			require.Len(t, evs, 1)
			assert.Equal(t, documents.EventDocumentVersionReceived, evs[0].Type)
			assert.Equal(t, f.id.TenantID, evs[0].OrderingKey)
			assert.NotContains(t, evs[0].Payload, "tender_id")
			return nil
		})
		f.objects.EXPECT().DeleteStaged(gomock.Any(), documents.StagingKey(f.id.TenantID, lib.UploadID)).Return(nil)
		_, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{lib})
		require.NoError(t, err)
	})

	for name, gone := range map[string]func(*documents.Version){
		"deleted": func(v *documents.Version) { at := time.Now(); v.DeletedAt = &at },
		"purged":  func(v *documents.Version) { at := time.Now(); v.PurgedAt = &at },
	} {
		t.Run("an original "+name+" by the time its row lock is held is no original", func(t *testing.T) {
			f := newTenantFixture(t)
			stagedAs(f, r)
			orig := documents.Version{ID: uuid.New(), ObjectKey: "tenants/t/documents/o", TenantLevel: true}
			locked := orig
			gone(&locked)
			f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(orig, nil)
			f.tenant.EXPECT().GetForUpdate(gomock.Any(), f.id.TenantID, orig.ID).Return(locked, nil)
			f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
				assert.Nil(t, v.DuplicateOfID)
				assert.Equal(t, documents.TenantObjectKey(f.id.TenantID, r.UploadID), v.ObjectKey)
				return v, true, nil
			})
			f.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				assert.Equal(t, documents.EntryReceived, d.EntryType)
				return evidence.Entry{}, nil
			})
			_, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{r})
			require.NoError(t, err)
		})
	}

	t.Run("a repeated upload id inserts nothing and returns the version it made", func(t *testing.T) {
		f := newTenantFixture(t)
		stagedAs(f, r)
		made := documents.Version{ID: r.UploadID, TenantLevel: true, ContentHash: tenantHash}
		f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(made, nil)
		f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
			return v, false, nil
		})
		f.store.EXPECT().Get(gomock.Any(), f.id.TenantID, r.UploadID).Return(made, nil)
		got, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{r})
		require.NoError(t, err)
		assert.Equal(t, made, got[0])
	})

	t.Run("an upload id that names a version of a Tender or other bytes is not found", func(t *testing.T) {
		f := newTenantFixture(t)
		stagedAs(f, r)
		f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(documents.Version{}, documents.ErrNotFound)
		f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
			return v, false, nil
		})
		f.store.EXPECT().Get(gomock.Any(), f.id.TenantID, r.UploadID).Return(documents.Version{ID: r.UploadID, ContentHash: tenantHash}, nil)
		_, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{r})
		assert.ErrorIs(t, err, errcode.New(errcode.UploadNotFound, ""))
	})

	t.Run("the transaction runs again once when a concurrent recording took the original", func(t *testing.T) {
		f := newTenantFixture(t)
		stagedAs(f, r)
		f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), f.id.TenantID, tenantHash).Return(documents.Version{}, documents.ErrNotFound).Times(2)
		gomock.InOrder(
			f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).Return(documents.Version{}, false, documents.ErrOriginalExists),
			f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
				return v, true, nil
			}),
		)
		f.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
		_, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{r})
		require.NoError(t, err)
	})

	t.Run("a failed lookup, insert, append or announcement fails the recording", func(t *testing.T) {
		down := errors.New("down")
		steps := []func(f *tenantFixture){
			func(f *tenantFixture) {
				f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, down)
			},
			func(f *tenantFixture) {
				f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{ID: uuid.New()}, nil)
				f.tenant.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, down)
			},
			func(f *tenantFixture) {
				f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, documents.ErrNotFound)
				f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).Return(documents.Version{}, false, down)
			},
			func(f *tenantFixture) {
				f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, documents.ErrNotFound)
				f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).Return(documents.Version{}, true, nil)
				f.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
			},
			func(f *tenantFixture) {
				wrapped := "w"
				orig := documents.Version{ID: uuid.New(), WrappedDataKey: &wrapped}
				f.tenant.EXPECT().LiveTenantOriginal(gomock.Any(), gomock.Any(), gomock.Any()).Return(orig, nil)
				f.tenant.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), orig.ID).Return(orig, nil)
				f.tenant.EXPECT().InsertTenant(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
					v.AnnouncedAt = &time.Time{}
					return v, true, nil
				})
				f.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
				f.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)
			},
		}
		for i, step := range steps {
			f := newTenantFixture(t)
			lib := tenantRecording(documents.PurposeLibraryItem)
			stagedAs(f, lib)
			step(f)
			_, _, err := f.docs.TenantRecord(context.Background(), f.id, nil, []documents.Recording{lib})
			assert.ErrorIs(t, err, down, "step %d", i)
		}
	})
}

func TestTenantRecordReplayReturnsTheStoredVersions(t *testing.T) {
	f := newTenantFixture(t)
	r := tenantRecording(documents.PurposeLibraryItem)
	stored := documents.Version{ID: r.UploadID}
	keys := mocks.NewMockIdempotencyStore(gomock.NewController(t))
	tx := mocks.NewMockTransactor(gomock.NewController(t))
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f.docs.writes = write.NewRunner(tx, keys)
	key := &write.Key{Value: "k", Fingerprint: "f"}
	keys.EXPECT().Lookup(gomock.Any(), f.id.TenantID, "k").Return(&idempotency.Record{Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: resultVersion, ID: r.UploadID}}, nil)
	f.store.EXPECT().Get(gomock.Any(), f.id.TenantID, r.UploadID).Return(stored, nil)

	got, replayed, err := f.docs.TenantRecord(context.Background(), f.id, key, []documents.Recording{r})

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, []documents.Version{stored}, got)

	// A caller who holds no writer standing now is refused, and nothing stored is read.
	f.id.Roles = nil
	f.depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil)
	keys.EXPECT().Lookup(gomock.Any(), f.id.TenantID, "k").Return(&idempotency.Record{Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: resultVersion, ID: r.UploadID}}, nil)

	_, _, err = f.docs.TenantRecord(context.Background(), f.id, key, []documents.Recording{r})

	got2, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.RoleInsufficient, got2.Code)
}
