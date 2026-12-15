package lifecycle

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
)

// teCounter counts by key without its minute suffix, so a test never straddles a window.
type teCounter struct{ n map[string]int64 }

func (c *teCounter) Incr(_ context.Context, key string, _ time.Duration) (int64, error) {
	key = key[:strings.LastIndex(key, ":")]
	c.n[key]++
	return c.n[key], nil
}

type teRig struct {
	svc     *TenantExports
	store   *lifecyclemocks.MockDepartureStore
	objects *mocks.MockObjectStore
	keys    *mocks.MockKeyService
	crypto  *mocks.MockEncrypter
	outbox  *mocks.MockOutbox
	tenant  uuid.UUID
	export  uuid.UUID
	row     lifecycle.Departure
	plain   []byte
	wrapped string
	token   string
	events  []port.Event
}

type teRandom struct{}

func (teRandom) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i)
	}
	return len(p), nil
}

func newTERig(t *testing.T) *teRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &teRig{
		store: lifecyclemocks.NewMockDepartureStore(ctrl), objects: mocks.NewMockObjectStore(ctrl), keys: mocks.NewMockKeyService(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), outbox: mocks.NewMockOutbox(ctrl), tenant: uuid.New(), export: uuid.New(),
		plain: []byte(strings.Repeat("tenant export bytes ", 1000)), wrapped: "wrapped-key",
	}
	token, sum, err := lifecycle.NewLinkToken(make([]byte, 32))
	require.NoError(t, err)
	r.token = token
	opened := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	r.row = lifecycle.Departure{
		TenantID: r.tenant, State: lifecycle.DepartureExportReady, ExportID: &r.export, WindowOpenedAt: &opened, ExportTokenSHA256: sum,
		Protected: "cipher", ExportManifestHash: "abc",
		ExportParts: []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: int64(len(r.plain)), SHA256: "def"}},
	}
	r.store.EXPECT().Departure(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (lifecycle.Departure, error) { return r.row, nil }).AnyTimes()
	r.store.EXPECT().DepartureByExport(gomock.Any(), r.export).DoAndReturn(func(context.Context, uuid.UUID) (lifecycle.Departure, error) { return r.row, nil }).AnyTimes()

	key := make([]byte, 32)
	sealed, err := envelope.SealAll(key, r.plain)
	require.NoError(t, err)
	object := binary.BigEndian.AppendUint32(nil, uint32(len(r.wrapped)))
	object = append(append(object, r.wrapped...), sealed...)
	r.objects.EXPECT().GetRange(gomock.Any(), lifecycle.ExportObjectKey(r.tenant, "part-0001.zip"), "", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, off, n int64) ([]byte, error) { return object[off : off+n], nil }).AnyTimes()
	r.keys.EXPECT().UnwrapDataKey(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.export, r.wrapped).Return(key, nil).AnyTimes()
	r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		return nil
	}).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
		return fn(ctx)
	}).AnyTimes()
	r.svc = NewTenantExports(TenantExportDeps{
		Tx: tx, Store: r.store, Objects: r.objects, Keys: r.keys, Crypto: r.crypto, Outbox: r.outbox,
		Limiter: ratelimit.New(&teCounter{n: map[string]int64{}}), PerMinute: 3,
		LinkBaseURL: "https://app.example/export/", Window: 30 * 24 * time.Hour, Random: teRandom{},
	})
	return r
}

func (r *teRig) admin() identity.Identity {
	return identity.Identity{TenantID: r.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
}

func teCode(t *testing.T, err error) errcode.Code {
	t.Helper()
	var e *errcode.Error
	require.True(t, errors.As(err, &e), "want an errcode error, got %v", err)
	return e.Code
}

func readAll(t *testing.T, c PartContent) []byte {
	t.Helper()
	b, err := io.ReadAll(io.NewSectionReader(c.Content, 0, c.Size))
	require.NoError(t, err)
	return b
}

func TestTenantExportsListsThePartsWhileTheWindowIsOpen(t *testing.T) {
	r := newTERig(t)
	v, err := r.svc.Parts(context.Background(), r.admin())
	require.NoError(t, err)
	assert.Equal(t, r.export, v.ExportID)
	assert.Equal(t, lifecycle.DepartureExportReady, v.State)
	assert.Equal(t, "abc", v.ManifestSHA256)
	assert.Len(t, v.Parts, 1)

	r.row.State = lifecycle.DepartureWindowOpen
	r.row.ExportParts = nil
	v, err = r.svc.Parts(context.Background(), r.admin())
	require.NoError(t, err)
	assert.Empty(t, v.Parts, "a window whose export is still being built lists no part")
	assert.NotNil(t, v.Parts, "the list is empty, not null")
}

func TestTenantExportsRefuseWhatIsNotOffered(t *testing.T) {
	r := newTERig(t)
	for _, state := range []string{lifecycle.DepartureClosed, lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed} {
		r.row.State = state
		_, err := r.svc.Parts(context.Background(), r.admin())
		assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), state)
	}
	r.row.State = lifecycle.DepartureWindowOpen
	r.row.ExportID = nil
	_, err := r.svc.Parts(context.Background(), r.admin())
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a window with no export started")

	_, err = r.svc.Parts(context.Background(), identity.Identity{TenantID: r.tenant})
	assert.Equal(t, errcode.RoleInsufficient, teCode(t, err), "only a Tenant Admin lists the export")
}

func TestTenantExportsStreamADecryptedPart(t *testing.T) {
	r := newTERig(t)
	c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	require.NoError(t, err)
	assert.Equal(t, r.plain, readAll(t, c))
	assert.Equal(t, int64(len(r.plain)), c.Size)

	_, err = r.svc.Part(context.Background(), identity.Identity{TenantID: r.tenant}, "part-0001.zip")
	assert.Equal(t, errcode.RoleInsufficient, teCode(t, err))
}

func TestTenantExportsCheckThePartNameBeforeAnObjectKeyIsBuilt(t *testing.T) {
	r := newTERig(t)
	for _, name := range []string{"../part-0001.zip", "part-0002.zip", "part-1.zip", "", "part-0001.zip/../x", "manifest.json"} {
		_, err := r.svc.Part(context.Background(), r.admin(), name)
		assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), name)
	}
}

func TestTenantExportsMapPeerFailures(t *testing.T) {
	r := newTERig(t)
	ctrl := gomock.NewController(t)
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().GetRange(gomock.Any(), gomock.Any(), "", gomock.Any(), gomock.Any()).Return(nil, port.ErrObjectMissing)
	svc := NewTenantExports(TenantExportDeps{Store: r.store, Objects: objects, Keys: r.keys})
	_, err := svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a part object that is gone")

	objects = mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().GetRange(gomock.Any(), gomock.Any(), "", gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	svc = NewTenantExports(TenantExportDeps{Store: r.store, Objects: objects, Keys: r.keys})
	_, err = svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.Equal(t, errcode.ObjectStoreUnavailable, teCode(t, err))

	keys := mocks.NewMockKeyService(ctrl)
	keys.EXPECT().UnwrapDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	svc = NewTenantExports(TenantExportDeps{Store: r.store, Objects: r.objects, Keys: keys})
	_, err = svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.Equal(t, errcode.EncryptionUnavailable, teCode(t, err))
}

func TestTenantExportsServeTheHolderOfTheLink(t *testing.T) {
	r := newTERig(t)
	c, err := r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	require.NoError(t, err)
	assert.Equal(t, r.plain, readAll(t, c))
}

func TestTenantExportsRefuseALinkThatDoesNotMatch(t *testing.T) {
	r := newTERig(t)
	r.svc.d.PerMinute = 100
	other, _, err := lifecycle.NewLinkToken(append(make([]byte, 31), 1))
	require.NoError(t, err)
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", other, "203.0.113.9")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "another token")

	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", "short", "203.0.113.9")
	assert.Equal(t, errcode.ValidationFailed, teCode(t, err), "a token that is not 256 bits")

	r.row.State = lifecycle.DepartureDestroying
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "after the window")

	r.row.State, r.row.ExportTokenSHA256 = lifecycle.DepartureExportReady, ""
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "no link has been minted")
}

func TestTenantExportsCountAWrongTokenTowardTheLimit(t *testing.T) {
	r := newTERig(t)
	other, _, err := lifecycle.NewLinkToken(append(make([]byte, 31), 1))
	require.NoError(t, err)
	for range 3 {
		_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", other, "203.0.113.9")
		assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err))
	}
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.RateLimited, teCode(t, err), "the fourth call of the minute, even with the right token")

	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "198.51.100.1")
	assert.Equal(t, errcode.RateLimited, teCode(t, err), "the export's own limit covers every client address")
}

func TestTenantExportsRecordADownloadEvent(t *testing.T) {
	r := newTERig(t)
	c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	require.NoError(t, err)
	require.NoError(t, r.svc.Downloaded(context.Background(), c, lifecycle.ChannelInterface))
	require.Len(t, r.events, 1)
	assert.Equal(t, lifecycle.EventTenantExportDownloaded, r.events[0].Type)
	assert.Equal(t, r.tenant, r.events[0].TenantID)
	assert.Equal(t, lifecycle.ExportDownloadedEvent(r.export, "part-0001.zip", lifecycle.ChannelInterface), r.events[0].Payload)
}

func TestTenantExportsMintALinkWithTheTokenInItsFragment(t *testing.T) {
	r := newTERig(t)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, []port.Protected{{Table: lifecycle.DepartureTable, RowID: r.tenant, Ciphertext: "cipher"}}).
		Return([][]byte{[]byte("owner@example.com")}, nil)
	var stored string
	r.store.EXPECT().SetExportToken(gomock.Any(), r.tenant, r.export, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, sum string) (bool, error) { stored = sum; return true, nil })

	v, err := r.svc.Link(context.Background(), r.tenant, r.export)
	require.NoError(t, err)
	token, sum, err := lifecycle.NewLinkToken(func() []byte { b := make([]byte, 32); _, _ = teRandom{}.Read(b); return b }())
	require.NoError(t, err)
	assert.Equal(t, "https://app.example/export/"+r.export.String()+"#"+token, v.Link)
	assert.Equal(t, sum, stored, "only the hash of the token is stored")
	assert.Equal(t, "owner@example.com", v.Recipient)
	assert.True(t, v.ExpiresAt.Equal(time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)), "the window length after it opened")
}

func TestTenantExportsRefuseALinkForWhatIsNotReady(t *testing.T) {
	r := newTERig(t)
	other := uuid.New()
	_, err := r.svc.Link(context.Background(), r.tenant, other)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "another export id")
	r.row.State = lifecycle.DepartureWindowOpen
	_, err = r.svc.Link(context.Background(), r.tenant, r.export)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "an export still being built")
}

func TestTenantExportsAnswerEncryptionUnavailableWhenTheAddressCannotBeRead(t *testing.T) {
	r := newTERig(t)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).Return(nil, errors.New("down"))
	_, err := r.svc.Link(context.Background(), r.tenant, r.export)
	assert.Equal(t, errcode.EncryptionUnavailable, teCode(t, err))
}

func TestTenantExportsAnswerNotFoundWhenTheTenantHasNoDeparture(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockDepartureStore(ctrl)
	store.EXPECT().Departure(gomock.Any(), gomock.Any()).Return(lifecycle.Departure{}, lifecycle.ErrNotFound)
	store.EXPECT().DepartureByExport(gomock.Any(), gomock.Any()).Return(lifecycle.Departure{}, lifecycle.ErrNotFound)
	svc := NewTenantExports(TenantExportDeps{Store: store})
	tenant := uuid.New()
	_, err := svc.Parts(context.Background(), identity.Identity{TenantID: tenant, Roles: []string{identity.RoleTenantAdmin}})
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err))
	tok, _, _ := lifecycle.NewLinkToken(make([]byte, 32))
	_, err = svc.ByLink(context.Background(), uuid.New(), "part-0001.zip", tok, "x")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err))
}
