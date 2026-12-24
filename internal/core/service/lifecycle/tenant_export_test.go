package lifecycle

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// teCounter counts by key without its minute suffix, so a test never straddles a window.
type teCounter struct{ n map[string]int64 }

func (c *teCounter) Incr(_ context.Context, key string, _ time.Duration) (int64, error) {
	key = key[:strings.LastIndex(key, ":")]
	c.n[key]++
	return c.n[key], nil
}

type teRig struct {
	counter *teCounter
	svc     *TenantExports
	store   *lifecyclemocks.MockDepartureStore
	objects *mocks.MockObjectStore
	keys    *mocks.MockKeyService
	records *mocks.MockRecordKeys
	crypto  *mocks.MockEncrypter
	outbox  *mocks.MockOutbox
	tenant  uuid.UUID
	export  uuid.UUID
	row     lifecycle.Departure
	plain   []byte
	key     *libenv.DataKey
	wrapped string
	token   string
	events  []port.Event
	now     time.Time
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
	r := &teRig{counter: &teCounter{n: map[string]int64{}},
		store: lifecyclemocks.NewMockDepartureStore(ctrl), objects: mocks.NewMockObjectStore(ctrl), keys: mocks.NewMockKeyService(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), outbox: mocks.NewMockOutbox(ctrl), tenant: uuid.New(), export: uuid.New(),
		records: mocks.NewMockRecordKeys(ctrl),
		plain:   []byte(strings.Repeat("tenant export bytes ", 1000)),
		now:     time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC),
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

	key := datakey.NewSource(t).Key(r.export)
	r.key = key
	r.wrapped = string(key.Wrapped())
	sealed, err := envelope.SealAll(key, r.plain)
	require.NoError(t, err)
	object := binary.BigEndian.AppendUint32(nil, uint32(len(r.wrapped)))
	object = append(append(object, r.wrapped...), sealed...)
	r.objects.EXPECT().GetRange(gomock.Any(), lifecycle.ExportObjectKey(r.tenant, "part-0001.zip"), "", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, off, n int64) ([]byte, error) { return object[off : off+n], nil }).AnyTimes()
	// The part's key is under the erasure key (§19.6 export step 6): the document key service has no call to answer.
	r.records.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.export, r.wrapped).Return(key, nil).AnyTimes()
	r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		return nil
	}).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
		return fn(ctx)
	}).AnyTimes()
	r.svc = NewTenantExports(TenantExportDeps{
		Tx: tx, Store: r.store, Objects: r.objects, RecordKeys: r.records, Crypto: r.crypto, Outbox: r.outbox,
		Limiter: ratelimit.New(r.counter), PerMinute: 3,
		LinkBaseURL: "https://app.example/export/", Window: 30 * 24 * time.Hour, Random: teRandom{}, Now: func() time.Time { return r.now },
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

func TestTenantExportsCloseTheDataKeyWithThePart(t *testing.T) {
	r := newTERig(t)
	c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	require.NoError(t, err)
	assert.Equal(t, r.plain, readAll(t, c), "open while it streams")
	assert.False(t, datakey.Closed(r.key))
	c.Close()
	assert.True(t, datakey.Closed(r.key))
	PartContent{}.Close()
}

// teFlipBody changes the first byte of every body range, so each sealed part fails its tag.
type teFlipBody struct {
	port.ObjectStore
	bodyFrom int64
}

func (o teFlipBody) GetRange(ctx context.Context, key, version string, off, n int64) ([]byte, error) {
	b, err := o.ObjectStore.GetRange(ctx, key, version, off, n)
	if err != nil || off < o.bodyFrom {
		return b, err
	}
	out := append([]byte{}, b...)
	out[0] ^= 0xff
	return out, nil
}

func TestTenantExportsCountATamperedPartOnce(t *testing.T) {
	t.Run("a tampered part is counted once however many ranges fail", func(t *testing.T) {
		r := newTERig(t)
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		r.svc.d.Metrics = m
		r.svc.d.Objects = teFlipBody{ObjectStore: r.objects, bodyFrom: int64(4 + len(r.wrapped))}
		c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
		require.NoError(t, err)
		for range 2 {
			_, err = io.ReadAll(io.NewSectionReader(c.Content, 0, c.Size))
			require.ErrorIs(t, err, envelope.ErrTampered)
		}
	})
	t.Run("a clean part is not counted", func(t *testing.T) {
		r := newTERig(t)
		r.svc.d.Metrics = mocks.NewMockMetrics(gomock.NewController(t))
		c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
		require.NoError(t, err)
		assert.Equal(t, r.plain, readAll(t, c))
	})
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
	svc := NewTenantExports(TenantExportDeps{Store: r.store, Objects: objects, RecordKeys: r.records})
	_, err := svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a part object that is gone")

	objects = mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().GetRange(gomock.Any(), gomock.Any(), "", gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	svc = NewTenantExports(TenantExportDeps{Store: r.store, Objects: objects, RecordKeys: r.records})
	_, err = svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.Equal(t, errcode.ObjectStoreUnavailable, teCode(t, err))

	keys := mocks.NewMockRecordKeys(ctrl)
	keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	svc = NewTenantExports(TenantExportDeps{Store: r.store, Objects: r.objects, RecordKeys: keys})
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

func TestTenantExportsEndTheEarlierLinkWhenANewOneIsMinted(t *testing.T) {
	r := newTERig(t)
	r.svc.d.PerMinute = 100
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil)
	r.store.EXPECT().SetExportToken(gomock.Any(), r.tenant, r.export, gomock.Any(), "").DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, sum, _ string) (bool, error) {
			r.row.ExportTokenSHA256 = sum
			return true, nil
		})

	minted, err := r.svc.Link(context.Background(), r.tenant, r.export, nil)
	require.NoError(t, err)

	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "the token of the earlier link")
	_, fragment, _ := strings.Cut(minted.Link, "#")
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", fragment, "203.0.113.9")
	require.NoError(t, err)
}

func TestTenantExportsServeNoPartOutsideAReadyExport(t *testing.T) {
	r := newTERig(t)
	r.svc.d.PerMinute = 100
	refused := func(why string, name string) {
		_, err := r.svc.ByLink(context.Background(), r.export, name, r.token, "203.0.113.9")
		assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "by link: %s", why)
		_, err = r.svc.Part(context.Background(), r.admin(), name)
		assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "in the interface: %s", why)
	}
	refused("a part the export does not list", "part-0002.zip")
	for _, state := range []string{lifecycle.DepartureWindowOpen, lifecycle.DepartureClosed, lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed} {
		r.row.State = state
		refused(state, "part-0001.zip")
	}
	r.row.State, r.row.ExportID = lifecycle.DepartureExportReady, nil
	refused("no export id", "part-0001.zip")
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

	_, err = r.svc.ByLink(context.Background(), uuid.New(), "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.RateLimited, teCode(t, err), "naming another export does not give an address a new allowance")

	address := uuid.NewSHA1(uuid.NameSpaceURL, []byte("203.0.113.9")).String()
	assert.Equal(t, int64(5), r.counter.n["tnd:rl:"+uuid.Nil.String()+":export_download:"+address],
		"the address is counted over every export, as an id of its own and never as itself")
	assert.Equal(t, int64(4), r.counter.n["tnd:rl:"+r.export.String()+":export_download:tenant"],
		"the export's count, over every client address")
}

func TestTenantExportsRecordADownloadEvent(t *testing.T) {
	r := newTERig(t)
	c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	require.NoError(t, err)
	require.NoError(t, r.svc.Downloaded(context.Background(), c, lifecycle.ChannelInterface, 10, 19))
	require.Len(t, r.events, 1)
	assert.Equal(t, lifecycle.EventTenantExportDownloaded, r.events[0].Type)
	assert.Equal(t, r.tenant, r.events[0].TenantID)
	assert.Equal(t, lifecycle.ExportDownloadedEvent(r.export, "part-0001.zip", lifecycle.ChannelInterface, 10, 19), r.events[0].Payload)
}

func TestTenantExportsMintALinkWithTheTokenInItsFragment(t *testing.T) {
	r := newTERig(t)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, []port.Protected{{Table: lifecycle.DepartureTable, RowID: r.tenant, Ciphertext: "cipher"}}).
		Return([][]byte{[]byte("owner@example.com")}, nil)
	var stored string
	r.store.EXPECT().SetExportToken(gomock.Any(), r.tenant, r.export, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, sum, _ string) (bool, error) { stored = sum; return true, nil })

	v, err := r.svc.Link(context.Background(), r.tenant, r.export, nil)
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
	_, err := r.svc.Link(context.Background(), r.tenant, other, nil)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "another export id")
	for _, state := range []string{lifecycle.DepartureWindowOpen, lifecycle.DepartureClosed, lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed} {
		r.row.State = state
		_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
		assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a departure in %s", state)
	}
	r.row.State, r.row.Protected = lifecycle.DepartureExportReady, ""
	_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "no recipient address was recorded")
}

func TestTenantExportsAnswerEncryptionUnavailableWhenTheAddressCannotBeRead(t *testing.T) {
	r := newTERig(t)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).Return(nil, errors.New("down"))
	_, err := r.svc.Link(context.Background(), r.tenant, r.export, nil)
	assert.Equal(t, errcode.EncryptionUnavailable, teCode(t, err))
}

func TestTenantExportsAnswerNotFoundWhenTheTenantHasNoDeparture(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockDepartureStore(ctrl)
	store.EXPECT().Departure(gomock.Any(), gomock.Any()).Return(lifecycle.Departure{}, lifecycle.ErrNotFound).Times(2)
	store.EXPECT().DepartureByExport(gomock.Any(), gomock.Any()).Return(lifecycle.Departure{}, lifecycle.ErrNotFound)
	svc := NewTenantExports(TenantExportDeps{Store: store})
	tenant := uuid.New()
	_, err := svc.Parts(context.Background(), identity.Identity{TenantID: tenant, Roles: []string{identity.RoleTenantAdmin}})
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err))
	_, err = svc.Link(context.Background(), tenant, uuid.New(), nil)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a link")
	tok, _, _ := lifecycle.NewLinkToken(make([]byte, 32))
	_, err = svc.ByLink(context.Background(), uuid.New(), "part-0001.zip", tok, "x")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err))
}

func TestTenantExportsRefuseEveryDownloadOnceTheLinkHasExpired(t *testing.T) {
	r := newTERig(t)
	r.svc.d.PerMinute = 100
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil).AnyTimes()
	r.store.EXPECT().SetExportToken(gomock.Any(), r.tenant, r.export, gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
	expires := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

	r.now = expires.Add(-time.Second)
	_, err := r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	require.NoError(t, err, "the last second of the window")
	_, err = r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	require.NoError(t, err)
	_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
	require.NoError(t, err)

	r.now = expires
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "by link at the instant it ends")
	_, err = r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "through the interface")
	_, err = r.svc.Parts(context.Background(), r.admin())
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "the list")
	_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a new link for an export no longer offered")

	r.row.WindowOpenedAt, r.now = nil, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	ready := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	r.row.ExportReadyAt = &ready
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "203.0.113.9")
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "counted from the export when the opening time is unknown")
}

// teKeyed wires the link request to an idempotency store, which holds the answers by key.
type teKeyed struct {
	*teRig
	keys    *mocks.MockIdempotencyStore
	claimed bool
	done    *idempotency.Result
	fp      string
	// racing makes the first lookup find no record while another request completes the key before the next one.
	racing bool
}

func newTEKeyed(t *testing.T) *teKeyed {
	t.Helper()
	r := newTERig(t)
	ctrl := gomock.NewController(t)
	k := &teKeyed{teRig: r, keys: mocks.NewMockIdempotencyStore(ctrl), fp: "fingerprint"}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	k.svc.d.Writes = write.NewRunner(tx, k.keys)
	k.keys.EXPECT().Lookup(gomock.Any(), r.tenant, "key-1").DoAndReturn(func(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
		if k.racing && !k.claimed {
			k.claimed, k.done = true, &idempotency.Result{Status: 200}
			return nil, nil
		}
		if !k.claimed {
			return nil, nil
		}
		return &idempotency.Record{Fingerprint: k.fp, Result: k.done}, nil
	}).AnyTimes()
	k.keys.EXPECT().Claim(gomock.Any(), r.tenant, "key-1", k.fp, gomock.Any()).DoAndReturn(func(context.Context, uuid.UUID, string, string, *time.Time) (*idempotency.Record, error) {
		if k.racing {
			return &idempotency.Record{Fingerprint: k.fp, Result: k.done}, nil
		}
		k.claimed = true
		return nil, nil
	}).AnyTimes()
	k.keys.EXPECT().Complete(gomock.Any(), r.tenant, "key-1", gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, res idempotency.Result) error {
		k.done = &res
		return nil
	}).AnyTimes()
	return k
}

func (k *teKeyed) key() *write.Key { return &write.Key{Value: "key-1", Fingerprint: k.fp} }

func TestTenantExportsReturnTheSameLinkToARetriedKeyedRequest(t *testing.T) {
	k := newTEKeyed(t)
	raw := make([]byte, 32)
	_, _ = teRandom{}.Read(raw)
	token, sum, err := lifecycle.NewLinkToken(raw)
	require.NoError(t, err)
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, []port.Protected{{Table: lifecycle.DepartureTable, RowID: k.tenant, Ciphertext: "cipher"}}).
		Return([][]byte{[]byte("owner@example.com")}, nil)
	k.crypto.EXPECT().Encrypt(gomock.Any(), k.tenant, lifecycle.DepartureTable, k.export, []byte(token)).Return("token-cipher", nil)
	sets := 0
	k.store.EXPECT().SetExportToken(gomock.Any(), k.tenant, k.export, sum, "token-cipher").DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, string, string) (bool, error) { sets++; return true, nil })

	first, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	require.NoError(t, err)
	assert.Equal(t, 1, sets)

	k.row.ExportLinkProtected = "token-cipher"
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, []port.Protected{
		{Table: lifecycle.DepartureTable, RowID: k.tenant, Ciphertext: "cipher"},
		{Table: lifecycle.DepartureTable, RowID: k.export, Ciphertext: "token-cipher"},
	}).Return([][]byte{[]byte("owner@example.com"), []byte(token)}, nil)
	again, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	require.NoError(t, err)
	assert.Equal(t, first, again, "a retry gets the link of the first answer, and the emailed link stays valid")
	assert.Equal(t, 1, sets, "a retry mints and stores no new token")
}

func TestTenantExportsRefuseAReplayWhoseLinkIsGone(t *testing.T) {
	k := newTEKeyed(t)
	k.claimed, k.done = true, &idempotency.Result{Status: 200}
	_, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "the export was closed and its stored link cleared")

	k.row.ExportLinkProtected = "token-cipher"
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, gomock.Any()).Return(nil, errors.New("key gone"))
	_, err = k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	assert.Equal(t, errcode.EncryptionUnavailable, teCode(t, err))

	k.row.State = lifecycle.DepartureDestroying
	_, err = k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a tenant being destroyed has no link")
}

func TestTenantExportsRefuseAKeyUsedWithAnotherRequest(t *testing.T) {
	k := newTEKeyed(t)
	k.claimed, k.done = true, &idempotency.Result{Status: 200}
	_, err := k.svc.Link(context.Background(), k.tenant, k.export, &write.Key{Value: "key-1", Fingerprint: "another"})
	assert.Equal(t, errcode.IdempotencyKeyReused, teCode(t, err))
}

func TestTenantExportsKeepTheKeyUnclaimedWhenTheTokenCannotBeStored(t *testing.T) {
	k := newTEKeyed(t)
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil)
	k.crypto.EXPECT().Encrypt(gomock.Any(), k.tenant, lifecycle.DepartureTable, k.export, gomock.Any()).Return("", errors.New("down"))
	_, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	assert.Equal(t, errcode.EncryptionUnavailable, teCode(t, err))
	assert.False(t, k.claimed, "the encryption call ran before the key was claimed")

	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil)
	k.crypto.EXPECT().Encrypt(gomock.Any(), k.tenant, lifecycle.DepartureTable, k.export, gomock.Any()).Return("token-cipher", nil)
	k.store.EXPECT().SetExportToken(gomock.Any(), k.tenant, k.export, gomock.Any(), "token-cipher").Return(false, nil)
	_, err = k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "the export moved on before the token was set")
}

func TestTenantExportsPassOnAFailedDepartureRead(t *testing.T) {
	r := newTERig(t)
	down := errors.New("db down")
	store := lifecyclemocks.NewMockDepartureStore(gomock.NewController(t))
	store.EXPECT().Departure(gomock.Any(), r.tenant).Return(lifecycle.Departure{}, down).AnyTimes()
	store.EXPECT().DepartureByExport(gomock.Any(), r.export).Return(lifecycle.Departure{}, down).AnyTimes()
	r.svc.d.Store = store

	_, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
	assert.ErrorIs(t, err, down)
	_, err = r.svc.ByLink(context.Background(), r.export, "part-0001.zip", r.token, "client")
	assert.ErrorIs(t, err, down)
	_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
	assert.ErrorIs(t, err, down)
	_, err = r.svc.replayLink(context.Background(), r.tenant, r.export)
	assert.ErrorIs(t, err, down)
}

func TestTenantExportsStopAMintWhenTheTokenCannotBeMadeOrSet(t *testing.T) {
	r := newTERig(t)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil).AnyTimes()
	r.svc.d.Random = strings.NewReader("short")
	_, err := r.svc.Link(context.Background(), r.tenant, r.export, nil)
	require.Error(t, err, "the random source gave fewer than 32 bytes")

	r.svc.d.Random = teRandom{}
	r.store.EXPECT().SetExportToken(gomock.Any(), r.tenant, r.export, gomock.Any(), "").Return(false, errors.New("db down"))
	_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
	require.Error(t, err)

	r.store.EXPECT().SetExportToken(gomock.Any(), r.tenant, r.export, gomock.Any(), "").Return(false, nil)
	_, err = r.svc.Link(context.Background(), r.tenant, r.export, nil)
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "the export moved on before the token was set")
}

func TestTenantExportsKeepTheKeyUnansweredWhenTheTokenWriteFails(t *testing.T) {
	k := newTEKeyed(t)
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil)
	k.crypto.EXPECT().Encrypt(gomock.Any(), k.tenant, lifecycle.DepartureTable, k.export, gomock.Any()).Return("token-cipher", nil)
	k.store.EXPECT().SetExportToken(gomock.Any(), k.tenant, k.export, gomock.Any(), "token-cipher").Return(false, errors.New("db down"))
	_, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	require.Error(t, err)
	assert.Nil(t, k.done, "a failed write completes no key")
}

func TestTenantExportsReplayTheLinkWhenAnotherRequestCompletedTheKeyFirst(t *testing.T) {
	k := newTEKeyed(t)
	k.row.ExportLinkProtected = "token-cipher"
	k.racing = true
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, []port.Protected{{Table: lifecycle.DepartureTable, RowID: k.tenant, Ciphertext: "cipher"}}).
		Return([][]byte{[]byte("owner@example.com")}, nil)
	k.crypto.EXPECT().Encrypt(gomock.Any(), k.tenant, lifecycle.DepartureTable, k.export, gomock.Any()).Return("token-cipher-2", nil)
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, []port.Protected{
		{Table: lifecycle.DepartureTable, RowID: k.tenant, Ciphertext: "cipher"},
		{Table: lifecycle.DepartureTable, RowID: k.export, Ciphertext: "token-cipher"},
	}).Return([][]byte{[]byte("owner@example.com"), []byte(k.token)}, nil)
	view, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	require.NoError(t, err)
	assert.Contains(t, view.Link, "#"+k.token, "the request that lost the race answers with the link the winner stored")
}

func TestTenantExportsMapAPartThatCannotBeOpened(t *testing.T) {
	r := newTERig(t)
	key := lifecycle.ExportObjectKey(r.tenant, "part-0001.zip")
	header := binary.BigEndian.AppendUint32(nil, uint32(len(r.wrapped)))
	down := errors.New("store down")
	cases := map[string]func(o *mocks.MockObjectStore){
		"a header that is short": func(o *mocks.MockObjectStore) {
			o.EXPECT().GetRange(gomock.Any(), key, "", int64(0), int64(4)).Return([]byte{1}, nil)
		},
		"a wrapped key that cannot be read": func(o *mocks.MockObjectStore) {
			o.EXPECT().GetRange(gomock.Any(), key, "", int64(0), int64(4)).Return(header, nil)
			o.EXPECT().GetRange(gomock.Any(), key, "", int64(4), int64(len(r.wrapped))).Return(nil, down)
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			o := mocks.NewMockObjectStore(gomock.NewController(t))
			arrange(o)
			r.svc.d.Objects = o
			_, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
			require.Error(t, err)
		})
	}

	t.Run("a body that cannot be read", func(t *testing.T) {
		o := mocks.NewMockObjectStore(gomock.NewController(t))
		o.EXPECT().GetRange(gomock.Any(), key, "", int64(0), int64(4)).Return(header, nil)
		o.EXPECT().GetRange(gomock.Any(), key, "", int64(4), int64(len(r.wrapped))).Return([]byte(r.wrapped), nil)
		o.EXPECT().GetRange(gomock.Any(), key, "", gomock.Any(), gomock.Any()).Return(nil, down)
		r.svc.d.Objects = o
		c, err := r.svc.Part(context.Background(), r.admin(), "part-0001.zip")
		require.NoError(t, err)
		_, err = io.ReadAll(io.NewSectionReader(c.Content, 0, c.Size))
		assert.Equal(t, errcode.ObjectStoreUnavailable, teCode(t, err))
	})
}

func TestTenantExportsReplayTheLinkValidNowUntilAnUnkeyedMint(t *testing.T) {
	k := newTEKeyed(t)
	k.crypto.EXPECT().Decrypt(gomock.Any(), k.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			out := [][]byte{[]byte("owner@example.com")}
			if len(items) == 2 {
				out = append(out, []byte(items[1].Ciphertext))
			}
			return out, nil
		}).AnyTimes()
	k.crypto.EXPECT().Encrypt(gomock.Any(), k.tenant, lifecycle.DepartureTable, k.export, gomock.Any()).Return("first-token", nil)
	k.store.EXPECT().SetExportToken(gomock.Any(), k.tenant, k.export, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, _, protected string) (bool, error) {
			k.row.ExportLinkProtected = protected
			return true, nil
		}).Times(2)
	_, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	require.NoError(t, err)

	k.row.ExportLinkProtected = "later-keyed-token"
	again, err := k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(again.Link, "#later-keyed-token"), "§5.2.1.12.4 a replay returns the link valid now: %s", again.Link)

	_, err = k.svc.Link(context.Background(), k.tenant, k.export, nil)
	require.NoError(t, err)
	_, err = k.svc.Link(context.Background(), k.tenant, k.export, k.key())
	assert.Equal(t, errcode.TenantExportNotFound, teCode(t, err), "a later mint without a key leaves nothing to replay")
}
