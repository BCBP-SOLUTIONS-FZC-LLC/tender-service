package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// promoKeys is an in-memory idempotency store: one row per key, as the database holds it.
type promoKeys struct {
	port.IdempotencyStore
	rows map[string]*idempotency.Record
}

func (k *promoKeys) Claim(_ context.Context, _ uuid.UUID, key, fp string, lease *time.Time) (*idempotency.Record, error) {
	if r, ok := k.rows[key]; ok {
		c := *r
		return &c, nil
	}
	k.rows[key] = &idempotency.Record{Fingerprint: fp, LeaseUntil: lease}
	return nil, nil
}

func (k *promoKeys) Lookup(_ context.Context, _ uuid.UUID, key string) (*idempotency.Record, error) {
	if r, ok := k.rows[key]; ok {
		c := *r
		return &c, nil
	}
	return nil, nil
}

func (k *promoKeys) SetPending(_ context.Context, _ uuid.UUID, key, typ string, id uuid.UUID) error {
	k.rows[key].ActsOnType, k.rows[key].ActsOnID = typ, id
	return nil
}

func (k *promoKeys) SetPendingRequest(_ context.Context, _ uuid.UUID, key, protected string) error {
	k.rows[key].Pending = protected
	return nil
}

func (k *promoKeys) Complete(_ context.Context, _ uuid.UUID, key string, res idempotency.Result) error {
	k.rows[key].Result = &res
	return nil
}

func (k *promoKeys) Release(_ context.Context, _ uuid.UUID, key string) error {
	delete(k.rows, key)
	return nil
}

type promoEnv struct {
	svc      *Authoring
	tenders  *lifecyclemocks.MockTenderAccess
	reads    *authoringmocks.MockReadStore
	promos   *authoringmocks.MockPromotionStore
	promoter *authoringmocks.MockLibraryPromoter
	objects  *mocks.MockObjectStore
	crypto   *mocks.MockEncrypter
	evidence *mocks.MockEvidenceLog
	keys     *promoKeys
	tenant   uuid.UUID
	tender   lifecycle.Tender
	section  authoring.Section
	version  authoring.ContentVersion
	owning   uuid.UUID
	caller   identity.Identity
	key      *write.Key
	req      PromotionRequest
	entries  []evidence.Draft
	promoted bool
}

// promoTenantTx marks a context inside the tenant transaction of the fake transactor.
type promoTenantTx struct{}

func newPromoEnv(t *testing.T) *promoEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	run := func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(run).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, tenant uuid.UUID, fn func(context.Context) error) error {
			return fn(context.WithValue(ctx, promoTenantTx{}, tenant))
		}).AnyTimes()
	e := &promoEnv{
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), reads: authoringmocks.NewMockReadStore(ctrl),
		promos: authoringmocks.NewMockPromotionStore(ctrl), promoter: authoringmocks.NewMockLibraryPromoter(ctrl),
		objects: mocks.NewMockObjectStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl), evidence: mocks.NewMockEvidenceLog(ctrl),
		keys: &promoKeys{rows: map[string]*idempotency.Record{}}, tenant: uuid.New(), owning: uuid.New(),
		key: &write.Key{Value: "promote-key", Fingerprint: "fp"},
	}
	e.tender = lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateActive}
	versionID := uuid.New()
	e.section = authoring.Section{ID: uuid.New(), TenantID: e.tenant, DeliverableID: uuid.New(), State: authoring.SectionApproved, CurrentContentVersionID: &versionID}
	e.version = authoring.ContentVersion{ID: versionID, TenantID: e.tenant, SectionID: e.section.ID, ObjectKey: "tenants/x/versions/y"}
	e.caller = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{e.owning: identity.LevelApprover}}
	valid := "2027-01-31"
	e.req = PromotionRequest{Title: "Safety statement", OwningDepartmentID: e.owning, ValidUntil: &valid}
	e.svc = New(Deps{
		Tx: tx, Reads: e.reads, Tenders: e.tenders, Promotions: e.promos, Promoter: e.promoter, Objects: e.objects,
		Crypto: e.crypto, Evidence: e.evidence, Writes: write.NewRunner(tx, e.keys), Lease: time.Minute,
	})
	e.svc.newID = uuid.New
	e.svc.now = func() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) }
	return e
}

// stub answers the reads every promotion makes before its checks.
func (e *promoEnv) stub() {
	// The route loads with the strong grant check, a replay with the ordinary one.
	e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender.ID, access.LevelView, gomock.Any()).DoAndReturn(
		func(context.Context, identity.Identity, uuid.UUID, access.Level, bool) (lifecycle.Tender, error) {
			return e.tender, nil
		}).AnyTimes()
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender.ID, e.section.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.Section, error) {
			return e.section, nil
		}).AnyTimes()
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender.ID, e.section.DeliverableID).Return(
		authoring.Deliverable{ID: e.section.DeliverableID, OwningDepartmentID: e.owning}, nil).AnyTimes()
	e.reads.EXPECT().ContentVersion(gomock.Any(), e.tenant, e.section.ID, e.version.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.ContentVersion, error) {
			return e.version, nil
		}).AnyTimes()
	e.promos.EXPECT().PromotedItem(gomock.Any(), e.tenant, e.tender.ID, e.version.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (portauth.PromotedItem, error) {
			if !e.promoted {
				return portauth.PromotedItem{}, authoring.ErrNotFound
			}
			return portauth.PromotedItem{LibraryItem: portauth.LibraryItem{ItemID: uuid.Nil, VersionNo: 1}}, nil
		}).AnyTimes()
	e.crypto.EXPECT().Encrypt(gomock.Any(), e.tenant, "idempotency_key", e.version.ID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
			return "sealed:" + string(plain), nil
		}).AnyTimes()
	e.crypto.EXPECT().Decrypt(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			if items[0].Table == "idempotency_key" {
				return [][]byte{[]byte(strings.TrimPrefix(items[0].Ciphertext, "sealed:"))}, nil
			}
			return [][]byte{[]byte("decrypted content")}, nil
		}).AnyTimes()
	e.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		e.entries = append(e.entries, d)
		e.promoted = true
		return evidence.Entry{Seq: 1}, nil
	}).AnyTimes()
}

func (e *promoEnv) run(t *testing.T) (Promotion, bool, error) {
	t.Helper()
	e.stub()
	return e.svc.PromoteToLibrary(context.Background(), e.caller, e.key, e.tender.ID, e.section.ID, e.version.ID, e.req)
}

// A grant removed a moment ago must not let a promotion through, so the grant check is the strong one (§12 rule 2).
func TestPromoteToLibraryLoadsTheTenderWithTheStrongGrantCheck(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender.ID, access.LevelView, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

	_, _, err := e.svc.PromoteToLibrary(context.Background(), e.caller, e.key, e.tender.ID, e.section.ID, e.version.ID, e.req)

	require.ErrorIs(t, err, errcode.New(errcode.TenderNotFound, ""))
}

func TestPromoteToLibraryRefusals(t *testing.T) {
	t.Parallel()
	closed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	text := "a replacement text"
	cases := []struct {
		name  string
		setup func(e *promoEnv)
		code  errcode.Code
		field string
	}{
		{"a preparator holds no approval", func(e *promoEnv) { e.caller.Departments[e.owning] = identity.LevelPreparator }, errcode.RoleInsufficient, ""},
		{"a Section of another Tender", func(e *promoEnv) {
			e.reads = authoringmocks.NewMockReadStore(gomock.NewController(t))
			e.svc.d.Reads = e.reads
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Section{}, authoring.ErrNotFound)
		}, errcode.SectionNotFound, ""},
		{"a file version cannot be text", func(e *promoEnv) { name := "bond.pdf"; e.version.FileName = &name }, errcode.ContentVersionNotFound, ""},
		{"a Section not approved", func(e *promoEnv) { e.section.State = authoring.SectionInReview }, errcode.ContentNotApproved, ""},
		{"a version that is not the current one", func(e *promoEnv) { other := uuid.New(); e.section.CurrentContentVersionID = &other }, errcode.ContentNotApproved, ""},
		{"an open restricted Tender", func(e *promoEnv) { e.tender.Restricted = true }, errcode.LibraryPromotionRestricted, ""},
		{"a closed restricted Tender by a department approver", func(e *promoEnv) {
			e.tender.Restricted, e.tender.TerminalAt = true, &closed
			e.req.Text = &text
		}, errcode.RoleInsufficient, ""},
		{"a closed restricted Tender with no text", func(e *promoEnv) {
			e.tender.Restricted, e.tender.TerminalAt = true, &closed
			e.caller.Roles = []string{identity.RoleTenderAdmin}
		}, errcode.ValidationFailed, "text"},
		{"text for an unrestricted Tender", func(e *promoEnv) { e.req.Text = &text }, errcode.ValidationFailed, "text"},
		{"no validity date", func(e *promoEnv) { e.req.ValidUntil = nil }, errcode.LibraryValidityRequired, ""},
		{"an item filed under a department the approver does not approve for", func(e *promoEnv) {
			e.req.OwningDepartmentID = uuid.New()
		}, errcode.RoleInsufficient, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			tc.setup(e)
			_, _, err := e.run(t)
			var ec *errcode.Error
			require.ErrorAs(t, err, &ec)
			assert.Equal(t, tc.code, ec.Code)
			if tc.field != "" {
				require.Len(t, ec.Fields, 1)
				assert.Equal(t, tc.field, ec.Fields[0].Field)
			}
			assert.Empty(t, e.entries)
			assert.Empty(t, e.keys.rows)
		})
	}
}

func TestPromoteToLibraryRecordsThePromotion(t *testing.T) {
	t.Parallel()
	closed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	text := "admin supplied text"
	cases := []struct {
		name     string
		setup    func(e *promoEnv)
		wantText string
		replaced bool
	}{
		{"an unrestricted Tender promotes the decrypted content", func(e *promoEnv) {
			e.objects.EXPECT().Get(gomock.Any(), e.version.ObjectKey, "").Return(io.NopCloser(strings.NewReader("ciphertext")), nil)
		}, "decrypted content", false},
		{"a closed restricted Tender promotes the admin's text and reads no object", func(e *promoEnv) {
			e.tender.Restricted, e.tender.TerminalAt = true, &closed
			e.caller.Roles = []string{identity.RoleTenderAdmin}
			e.req.Text = &text
		}, text, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			tc.setup(e)
			var got portauth.LibraryPromotionCall
			var gotKey string
			item := portauth.LibraryItem{ItemID: uuid.New(), VersionID: uuid.New(), VersionNo: 1}
			e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _ uuid.UUID, key string, c portauth.LibraryPromotionCall) (portauth.LibraryItem, error) {
					gotKey, got = key, c
					return item, nil
				})
			e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)
			e.stub()
			_, created, err := e.svc.PromoteToLibrary(context.Background(), e.caller, e.key, e.tender.ID, e.section.ID, e.version.ID, e.req)
			require.NoError(t, err)
			assert.True(t, created)
			assert.Equal(t, tc.wantText, got.Text)
			assert.Equal(t, "library-promotion-"+e.version.ID.String(), gotKey)
			assert.Equal(t, e.version.ID, got.SourceContentVersionID)
			assert.Equal(t, e.tender.ID, got.SourceTenderID)
			require.Len(t, e.entries, 1)
			assert.Equal(t, authoring.EntryLibraryPromotion, e.entries[0].EntryType)
			assert.Equal(t, e.tender.ID, e.entries[0].ChainKey)
			facts := e.entries[0].Payload
			assert.Equal(t, e.version.ID, facts["content_version_id"])
			assert.Equal(t, e.section.ID, facts["section_id"])
			assert.Equal(t, item.ItemID, facts["library_item_id"])
			assert.Equal(t, item.VersionID, facts["library_item_version_id"])
			assert.Equal(t, item.VersionNo, facts["library_item_version_no"])
			assert.Equal(t, tc.replaced, facts["text_replaced"])
			if tc.replaced {
				assert.Equal(t, evidence.HashText(text), facts["text_sha256"])
			} else {
				assert.NotContains(t, facts, "text_sha256")
			}
			assert.NotContains(t, facts, "text")
			assert.NotNil(t, e.keys.rows[e.key.Value].Result)
		})
	}
}

func TestPromoteToLibrarySendsOneValidityDate(t *testing.T) {
	t.Parallel()
	validUntil, reviewBy := "2027-01-31", "2026-12-31"
	cases := []struct {
		name                       string
		validUntil, reviewBy       *string
		wantValidUntil, wantReview *string
	}{
		{"both dates: the validity end wins and the review date is cleared", &validUntil, &reviewBy, &validUntil, nil},
		{"a validity end alone is sent", &validUntil, nil, &validUntil, nil},
		{"a review date alone is sent", nil, &reviewBy, nil, &reviewBy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			e.req.ValidUntil, e.req.ReviewBy = tc.validUntil, tc.reviewBy
			e.objects.EXPECT().Get(gomock.Any(), e.version.ObjectKey, "").Return(io.NopCloser(strings.NewReader("ciphertext")), nil)
			var got portauth.LibraryPromotionCall
			e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _ uuid.UUID, _ string, c portauth.LibraryPromotionCall) (portauth.LibraryItem, error) {
					got = c
					return portauth.LibraryItem{ItemID: uuid.New(), VersionID: uuid.New(), VersionNo: 1}, nil
				})
			e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)

			_, _, err := e.run(t)

			require.NoError(t, err)
			assert.Equal(t, tc.wantValidUntil, got.ValidUntil)
			assert.Equal(t, tc.wantReview, got.ReviewBy)
		})
	}
}

func TestPromoteToLibraryAnAlreadyPromotedVersionAnswersWithoutACall(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.promoted = true
	p, created, err := e.run(t)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, e.version.ID, p.ContentVersionID)
	assert.Equal(t, 200, e.keys.rows[e.key.Value].Result.Status)
	again, created, err := e.svc.PromoteToLibrary(context.Background(), e.caller, e.key, e.tender.ID, e.section.ID, e.version.ID, e.req)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, p.ContentVersionID, again.ContentVersionID)
	assert.Empty(t, e.entries)
}

func TestPromoteToLibraryFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("peer down")
	cases := []struct {
		name  string
		setup func(e *promoEnv)
		code  errcode.Code
	}{
		{"the object cannot be read", func(e *promoEnv) {
			e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(nil, boom)
		}, errcode.ObjectStoreUnavailable},
		{"the content cannot be decrypted", func(e *promoEnv) {
			e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
			e.crypto.EXPECT().Decrypt(gomock.Any(), e.tenant, gomock.Any()).Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
		}, errcode.EncryptionUnavailable},
		{"the call fails", func(e *promoEnv) {
			e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
			e.promoter.EXPECT().Promote(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(portauth.LibraryItem{}, boom)
		}, errcode.Code{}},
		{"the text is longer than a library answer", func(e *promoEnv) {
			long := strings.Repeat("a", MaxPromotionText+1)
			e.tender.Restricted, e.tender.TerminalAt = true, new(time.Time)
			e.caller.Roles = []string{identity.RoleTenderAdmin}
			e.req.Text = &long
		}, errcode.ValidationFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			tc.setup(e)
			_, _, err := e.run(t)
			require.Error(t, err)
			if tc.code != (errcode.Code{}) {
				assert.ErrorIs(t, err, errcode.New(tc.code, ""))
			}
			assert.Empty(t, e.entries)
			row := e.keys.rows[e.key.Value]
			assert.Nil(t, row.Result)
			assert.True(t, strings.HasPrefix(row.Pending, `sealed:{"tender_id":"`+e.tender.ID.String()),
				"the sealed request stays on the key row for the repair job (§7.6.9 step 7)")
		})
	}
}

func TestPromoteToLibraryWhileTheFirstRequestHoldsTheKeyMakesNoCall(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	lease := time.Now().Add(time.Hour)
	e.keys.rows[e.key.Value] = &idempotency.Record{Fingerprint: e.key.Fingerprint, LeaseUntil: &lease}
	// The text is read before the key is claimed; the promoter has no expectation, so a call fails the test.
	e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil).AnyTimes()

	_, _, err := e.run(t)

	assert.ErrorIs(t, err, errcode.New(errcode.IdempotencyKeyInFlight, ""))
	assert.Empty(t, e.entries)
}

func TestPromotionRepairsAStaleRow(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
	e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, "library-promotion-"+e.version.ID.String(), gomock.Any()).Return(
		portauth.LibraryItem{ItemID: uuid.New(), VersionID: uuid.New(), VersionNo: 2}, nil)
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil).Times(2)
	e.stub()
	// The request stopped after its call: the row holds the sealed request and no result.
	sealed, err := e.svc.d.Crypto.Encrypt(context.Background(), e.tenant, "idempotency_key", e.version.ID,
		[]byte(`{"tender_id":"`+e.tender.ID.String()+`","section_id":"`+e.section.ID.String()+`","title":"T","owning_department_id":"`+uuid.NewString()+`","valid_until":"2027-01-31","user_id":"`+uuid.NewString()+`"}`))
	require.NoError(t, err)
	e.keys.rows["stale"] = &idempotency.Record{Fingerprint: "fp", Pending: sealed, ActsOnType: ResultLibraryPromotion, ActsOnID: e.version.ID}

	other, err := e.svc.RepairStale(context.Background(), port.StaleRow{TenantID: e.tenant, Key: "stale", ResultType: "grant", ResultID: e.version.ID})
	require.NoError(t, err)
	assert.Equal(t, port.StaleLeft, other)

	out, err := e.svc.RepairStale(context.Background(), port.StaleRow{TenantID: e.tenant, Key: "stale", ResultType: ResultLibraryPromotion, ResultID: e.version.ID})
	require.NoError(t, err)
	assert.Equal(t, port.StaleRepaired, out)
	require.Len(t, e.entries, 1)
	assert.Equal(t, 201, e.keys.rows["stale"].Result.Status)

	left, err := e.svc.RepairStale(context.Background(), port.StaleRow{TenantID: e.tenant, Key: "stale", ResultType: ResultLibraryPromotion, ResultID: e.version.ID})
	require.NoError(t, err)
	assert.Equal(t, port.StaleLeft, left)

	// A row that holds no stored request is one whose outcome is not known: the sweep leaves it and calls nothing.
	e.keys.rows["unsent"] = &idempotency.Record{Fingerprint: "fp", ActsOnType: ResultLibraryPromotion, ActsOnID: e.version.ID}
	left, err = e.svc.RepairStale(context.Background(), port.StaleRow{TenantID: e.tenant, Key: "unsent", ResultType: ResultLibraryPromotion, ResultID: e.version.ID})
	require.NoError(t, err)
	assert.Equal(t, port.StaleLeft, left)
	assert.Nil(t, e.keys.rows["unsent"].Result)
}

func TestPromoteToLibraryReadFailuresAreReturned(t *testing.T) {
	t.Parallel()
	boom := errors.New("store down")
	cases := []struct {
		name string
		fail func(e *promoEnv, ctrl *gomock.Controller)
	}{
		{"the Tender cannot be loaded", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, boom)
		}},
		{"the Section cannot be read", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Section{}, boom)
		}},
		{"the Deliverable cannot be read", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.section, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{}, boom)
		}},
		{"the content version cannot be read", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.section, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{OwningDepartmentID: e.owning}, nil)
			e.reads.EXPECT().ContentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.ContentVersion{}, boom)
		}},
		{"the promotion record cannot be read", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.section, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{OwningDepartmentID: e.owning}, nil)
			e.reads.EXPECT().ContentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.version, nil)
			e.promos.EXPECT().PromotedItem(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(portauth.PromotedItem{}, boom)
		}},
		{"the request cannot be sealed", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.section, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{OwningDepartmentID: e.owning}, nil)
			e.reads.EXPECT().ContentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.version, nil)
			e.promos.EXPECT().PromotedItem(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(portauth.PromotedItem{}, authoring.ErrNotFound)
			e.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", boom)
		}},
		{"the Tender cannot be locked after the call", func(e *promoEnv, c *gomock.Controller) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Section(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.section, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{OwningDepartmentID: e.owning}, nil)
			e.reads.EXPECT().ContentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.version, nil)
			e.promos.EXPECT().PromotedItem(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(portauth.PromotedItem{}, authoring.ErrNotFound)
			e.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("sealed", nil)
			e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
			e.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte("text")}, nil)
			e.promoter.EXPECT().Promote(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(portauth.LibraryItem{}, nil)
			e.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, boom)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			tc.fail(e, nil)
			_, _, err := e.svc.PromoteToLibrary(context.Background(), e.caller, e.key, e.tender.ID, e.section.ID, e.version.ID, e.req)
			require.ErrorIs(t, err, boom)
			assert.Empty(t, e.entries)
		})
	}
}

func TestPromoteToLibraryRecordedWhileTheCallRanAnswersWithoutASecondEntry(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
	e.promoter.EXPECT().Promote(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, string, portauth.LibraryPromotionCall) (portauth.LibraryItem, error) {
			e.promoted = true
			return portauth.LibraryItem{}, nil
		})
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)
	_, created, err := e.run(t)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Empty(t, e.entries)
	assert.Equal(t, 200, e.keys.rows[e.key.Value].Result.Status)
}

func TestPromoteToLibraryRepeatOfACompletedKeyReplaysItsAnswer(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.keys.rows[e.key.Value] = &idempotency.Record{Fingerprint: e.key.Fingerprint, Result: &idempotency.Result{Status: 201, Type: ResultLibraryPromotion, ID: e.version.ID}}
	e.promoted = true
	p, created, err := e.run(t)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, e.version.ID, p.ContentVersionID)

	e.key = &write.Key{Value: e.key.Value, Fingerprint: "another body"}
	_, _, err = e.svc.PromoteToLibrary(context.Background(), e.caller, e.key, e.tender.ID, e.section.ID, e.version.ID, e.req)
	var ec *errcode.Error
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, errcode.IdempotencyKeyReused, ec.Code)
}

// promoStale seals a stopped promotion request on the key "stale", as the request leaves it after its call.
func promoStale(t *testing.T, e *promoEnv, text *string) port.StaleRow {
	t.Helper()
	body := map[string]any{"tender_id": e.tender.ID, "section_id": e.section.ID, "title": "T",
		"owning_department_id": uuid.New(), "valid_until": "2027-01-31", "user_id": uuid.New()}
	if text != nil {
		body["text"] = *text
	}
	plain, err := json.Marshal(body)
	require.NoError(t, err)
	sealed, err := e.svc.d.Crypto.Encrypt(context.Background(), e.tenant, "idempotency_key", e.version.ID, plain)
	require.NoError(t, err)
	e.keys.rows["stale"] = &idempotency.Record{Fingerprint: "fp", Pending: sealed, ActsOnType: ResultLibraryPromotion, ActsOnID: e.version.ID}
	return port.StaleRow{TenantID: e.tenant, Key: "stale", ResultType: ResultLibraryPromotion, ResultID: e.version.ID}
}

func TestPromotionRepairReadsTheContentVersionInTheTenantTransaction(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	var tenantOfRead any
	e.reads.EXPECT().ContentVersion(gomock.Any(), e.tenant, e.section.ID, e.version.ID).DoAndReturn(
		func(ctx context.Context, _, _, _ uuid.UUID) (authoring.ContentVersion, error) {
			tenantOfRead = ctx.Value(promoTenantTx{})
			return e.version, nil
		})
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil).Times(2)
	e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
	e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).Return(
		portauth.LibraryItem{ItemID: uuid.New(), VersionID: uuid.New(), VersionNo: 1}, nil)
	e.stub()
	row := promoStale(t, e, nil)

	out, err := e.svc.RepairStale(context.Background(), row)

	require.NoError(t, err)
	assert.Equal(t, port.StaleRepaired, out)
	assert.Equal(t, e.tenant, tenantOfRead)
}

func TestPromotionRepairOfATenderRestrictedSinceTheRequestReleasesTheRow(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.tender.Restricted = true
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)
	e.stub()
	row := promoStale(t, e, nil)

	out, err := e.svc.RepairStale(context.Background(), row)

	require.NoError(t, err)
	assert.Equal(t, port.StaleReleased, out)
	assert.NotContains(t, e.keys.rows, "stale")
	assert.Empty(t, e.entries)
}

func TestPromotionRepairOfAClosedRestrictedTenderWithCleanedTextSendsTheText(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	closed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.tender.Restricted, e.tender.TerminalAt = true, &closed
	text := "cleaned answer"
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil).Times(2)
	e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, call portauth.LibraryPromotionCall) (portauth.LibraryItem, error) {
			assert.Equal(t, text, call.Text)
			return portauth.LibraryItem{ItemID: uuid.New(), VersionID: uuid.New(), VersionNo: 1}, nil
		})
	e.stub()
	row := promoStale(t, e, &text)

	out, err := e.svc.RepairStale(context.Background(), row)

	require.NoError(t, err)
	assert.Equal(t, port.StaleRepaired, out)
	require.Len(t, e.entries, 1)
}

func TestPromoteToLibraryATenderAdminFilesTheItemUnderAnyDepartment(t *testing.T) {
	t.Parallel()
	e := newPromoEnv(t)
	e.caller.Departments = nil
	e.caller.Roles = []string{identity.RoleTenderAdmin}
	e.req.OwningDepartmentID = uuid.New()
	e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
	e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)
	e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, call portauth.LibraryPromotionCall) (portauth.LibraryItem, error) {
			assert.Equal(t, e.req.OwningDepartmentID, call.OwningDepartmentID)
			return portauth.LibraryItem{ItemID: uuid.New(), VersionID: uuid.New(), VersionNo: 1}, nil
		})

	_, created, err := e.run(t)

	require.NoError(t, err)
	assert.True(t, created)
}

func TestPromotionRepairDeletesTheRowOfARefusedPromotion(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		refusal error
		records bool
	}{
		"a 422 is recorded as a terminal failure": {errcode.Wrap(errcode.InternalError, "", portauth.ErrLibraryUnprocessable), true},
		"another refusal is not":                  {errcode.Wrap(errcode.InternalError, "", portauth.ErrLibraryRefused), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			failures := lifecyclemocks.NewMockFailureRecorder(gomock.NewController(t))
			e.svc.d.Failures = failures
			e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil).MinTimes(1)
			e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
			e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).Return(portauth.LibraryItem{}, tc.refusal)
			var got portlc.TerminalFailure
			if tc.records {
				failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
					got = f
					return nil
				})
			}
			e.stub()
			row := promoStale(t, e, nil)

			out, err := e.svc.RepairStale(context.Background(), row)

			require.NoError(t, err)
			assert.Equal(t, port.StaleReleased, out)
			assert.NotContains(t, e.keys.rows, "stale")
			assert.Empty(t, e.entries)
			if tc.records {
				assert.Equal(t, "library_promotion", got.Operation)
				assert.Equal(t, e.tenant, got.TenantID)
				assert.Equal(t, &e.tender.ID, got.TenderID)
				assert.Equal(t, &e.version.ID, got.SubjectID)
				assert.Equal(t, 1, got.Attempts)
				assert.Equal(t, "INTERNAL_ERROR", got.ErrorCode)
			}
		})
	}
}

func TestPromotionRepairLeavesTheRowWhenAReadOrTheCallFails(t *testing.T) {
	t.Parallel()
	down := errors.New("down")
	cases := map[string]func(e *promoEnv){
		"the stored request cannot be decrypted": func(e *promoEnv) {
			e.crypto.EXPECT().Decrypt(gomock.Any(), e.tenant, gomock.Any()).Return(nil, down)
		},
		"the content version cannot be read": func(e *promoEnv) {
			e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)
			e.reads.EXPECT().ContentVersion(gomock.Any(), e.tenant, e.section.ID, e.version.ID).Return(authoring.ContentVersion{}, down)
		},
		"the Company Records call fails": func(e *promoEnv) {
			e.tenders.EXPECT().Lock(gomock.Any(), e.tenant, e.tender.ID).Return(e.tender, nil)
			e.objects.EXPECT().Get(gomock.Any(), gomock.Any(), "").Return(io.NopCloser(strings.NewReader("c")), nil)
			e.promoter.EXPECT().Promote(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).Return(portauth.LibraryItem{}, down)
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPromoEnv(t)
			fail(e)
			e.stub()
			row := promoStale(t, e, nil)

			out, err := e.svc.RepairStale(context.Background(), row)

			require.Error(t, err)
			assert.Equal(t, port.StaleLeft, out)
			assert.Empty(t, e.entries, "no entry is written")
			assert.Nil(t, e.keys.rows["stale"].Result, "the next sweep takes the row again")
		})
	}
}
