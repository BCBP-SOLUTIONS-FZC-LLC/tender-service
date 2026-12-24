package commercial

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// secToday is the date of the rig's fixed clock.
const secToday = "2026-12-14"

// secRig is the Securities service over mocks whose transactions run their function in place. A call a test does not
// expect fails the test, so each case also checks that nothing after its failure ran.
type secRig struct {
	svc     *Securities
	store   *commercialmocks.MockSecurityStore
	docs    *commercialmocks.MockSecurityDocuments
	tenders *lifecyclemocks.MockTenderAccess
	keys    *mocks.MockIdempotencyStore
	id      identity.Identity
	tender  uuid.UUID
	sec     uuid.UUID
	doc     uuid.UUID

	entries   []evidence.Draft
	events    []port.Event
	entryErr  error
	failEntry string
	enqueueEr error
}

func newSecRig(t *testing.T) *secRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &secRig{
		store: commercialmocks.NewMockSecurityStore(ctrl), docs: commercialmocks.NewMockSecurityDocuments(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		id:     identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), RequestID: "req-1"},
		tender: uuid.New(), sec: uuid.New(), doc: uuid.New(),
	}
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if r.entryErr != nil && (r.failEntry == "" || r.failEntry == d.EntryType) {
			return evidence.Entry{}, r.entryErr
		}
		r.entries = append(r.entries, d)
		return evidence.Entry{}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		if r.enqueueEr != nil {
			return r.enqueueEr
		}
		r.events = append(r.events, evs...)
		return nil
	}).AnyTimes()
	r.svc = NewSecurities(SecurityDeps{Tx: tx, Store: r.store, Documents: r.docs, Tenders: r.tenders, Evidence: log, Outbox: outbox,
		Writes: write.NewRunner(tx, r.keys)})
	r.svc.now = func() time.Time { return time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) }
	r.svc.newID = func() uuid.UUID { return r.sec }
	return r
}

func secStr(s string) *string { return &s }

// writer expects the Tender read of a caller who may edit and the department check that admits them.
func (r *secRig) writer(state lifecycle.State, restricted bool) lifecycle.Tender {
	t := lifecycle.Tender{ID: r.tender, TenantID: r.id.TenantID, State: state, Restricted: restricted}
	r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(t, nil)
	r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(nil)
	return t
}

func (r *secRig) locked(t lifecycle.Tender) {
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(t, nil)
}

// record is a security of the rig's Tender.
func (r *secRig) record(kind commercial.SecurityKind, status commercial.SecurityStatus) commercial.Security {
	s := commercial.Security{ID: r.sec, TenantID: r.id.TenantID, TenderID: r.tender, Kind: kind, Status: status, RecordVersion: 4}
	if status != commercial.SecurityRequested && status != commercial.SecurityCancelled {
		s.ValidUntil = secStr("2027-03-01")
	}
	return s
}

func (r *secRig) entryTypes() []string {
	out := make([]string, len(r.entries))
	for i, e := range r.entries {
		out[i] = e.EntryType
	}
	return out
}

func TestNewSecuritiesMakesAFreshIDEachTime(t *testing.T) {
	s := NewSecurities(SecurityDeps{})
	a, b := s.newID(), s.newID()
	assert.NotEqual(t, uuid.Nil, a)
	assert.NotEqual(t, a, b)
	assert.False(t, s.now().IsZero(), "the default clock reads a time")
}

func TestSecuritiesList(t *testing.T) {
	down := errors.New("database down")
	kind, status := commercial.SecurityBidBond, commercial.SecurityReceived
	t.Run("a page of 2 reads 3 and reports that more follow", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
		rows := []commercial.Security{{ID: uuid.New()}, {ID: uuid.New()}, {ID: uuid.New()}}
		r.store.EXPECT().ListSecurities(gomock.Any(), r.id.TenantID, r.tender, portcomm.SecurityFilter{Kind: &kind, Status: &status, Limit: 3}).Return(rows, nil)
		got, more, err := r.svc.List(context.Background(), r.id, r.tender, portcomm.SecurityFilter{Kind: &kind, Status: &status, Limit: 2})
		require.NoError(t, err)
		assert.True(t, more)
		assert.Equal(t, rows[:2], got)
	})
	t.Run("the last page reports no more", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
		r.store.EXPECT().ListSecurities(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return([]commercial.Security{{ID: uuid.New()}}, nil)
		got, more, err := r.svc.List(context.Background(), r.id, r.tender, portcomm.SecurityFilter{Limit: 2})
		require.NoError(t, err)
		assert.False(t, more)
		assert.Len(t, got, 1)
	})
	t.Run("a caller without standing is refused before the store is read", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, portcomm.SecurityFilter{Limit: 2})
		assertCode(t, err, errcode.TenderNotFound)
	})
	t.Run("the store fails", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
		r.store.EXPECT().ListSecurities(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil, down)
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, portcomm.SecurityFilter{Limit: 2})
		assert.ErrorIs(t, err, down)
	})
}

func TestSecuritiesGet(t *testing.T) {
	down := errors.New("database down")
	cases := []struct {
		name    string
		stored  func(r *secRig) (commercial.Security, error)
		wantErr errcode.Code
		wantRaw error
	}{
		{name: "a record of the Tender", stored: func(r *secRig) (commercial.Security, error) {
			return r.record(commercial.SecurityBidBond, commercial.SecurityReceived), nil
		}},
		{name: "a record of another Tender is not found", stored: func(r *secRig) (commercial.Security, error) {
			s := r.record(commercial.SecurityBidBond, commercial.SecurityReceived)
			s.TenderID = uuid.New()
			return s, nil
		}, wantErr: errcode.SecurityNotFound},
		{name: "a missing record is not found", stored: func(*secRig) (commercial.Security, error) {
			return commercial.Security{}, commercial.ErrNotFound
		}, wantErr: errcode.SecurityNotFound},
		{name: "the store fails", stored: func(*secRig) (commercial.Security, error) { return commercial.Security{}, down }, wantRaw: down},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
			s, err := tc.stored(r)
			r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(s, err)
			got, err := r.svc.Get(context.Background(), r.id, r.tender, r.sec)
			switch {
			case tc.wantRaw != nil:
				assert.ErrorIs(t, err, tc.wantRaw)
			case tc.wantErr != (errcode.Code{}):
				assertCode(t, err, tc.wantErr)
			default:
				require.NoError(t, err)
				assert.Equal(t, s, got)
			}
		})
	}
	t.Run("a caller without standing is refused before the store is read", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		_, err := r.svc.Get(context.Background(), r.id, r.tender, r.sec)
		assertCode(t, err, errcode.GrantLevelInsufficient)
	})
}

func TestSecuritiesCoverage(t *testing.T) {
	down := errors.New("database down")
	covered := commercial.CoverageItem{SecurityID: uuid.New(), Kind: commercial.SecurityBidBond, Covers: true, DaysRemaining: 30}
	gap := commercial.CoverageItem{SecurityID: uuid.New(), Kind: commercial.SecurityPerformanceBond, Covers: false, DaysRemaining: 3}
	cases := []struct {
		name  string
		items []commercial.CoverageItem
		all   bool
	}{
		{name: "every security covers", items: []commercial.CoverageItem{covered, covered}, all: true},
		{name: "one gap", items: []commercial.CoverageItem{covered, gap}, all: false},
		{name: "no live security", items: nil, all: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
			r.store.EXPECT().SecurityCoverage(gomock.Any(), r.id.TenantID, r.tender).Return(tc.items, nil)
			got, err := r.svc.Coverage(context.Background(), r.id, r.tender)
			require.NoError(t, err)
			assert.Equal(t, tc.all, got.AllCovered)
			assert.Len(t, got.Items, len(tc.items))
			assert.NotNil(t, got.Items, "the response lists no null array")
			for i, it := range tc.items {
				assert.Equal(t, it, got.Items[i])
			}
		})
	}
	t.Run("a caller without standing", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		_, err := r.svc.Coverage(context.Background(), r.id, r.tender)
		assertCode(t, err, errcode.TenderNotFound)
	})
	t.Run("the store fails", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
		r.store.EXPECT().SecurityCoverage(gomock.Any(), r.id.TenantID, r.tender).Return(nil, down)
		_, err := r.svc.Coverage(context.Background(), r.id, r.tender)
		assert.ErrorIs(t, err, down)
	})
}

func TestSecuritiesCreate(t *testing.T) {
	down := errors.New("database down")
	fields := commercial.SecurityFields{Amount: secStr("500.00"), Currency: secStr("AED"), Beneficiary: secStr("Client"), ReturnableKey: secStr("bid_bond")}
	in := NewSecurity{Kind: commercial.SecurityBidBond, Fields: fields}

	t.Run("a request is stored as requested and its move from none is recorded", func(t *testing.T) {
		r := newSecRig(t)
		open := r.writer(lifecycle.StateActive, false)
		r.locked(open)
		want := commercial.Security{ID: r.sec, TenantID: r.id.TenantID, TenderID: r.tender, Kind: commercial.SecurityBidBond,
			Status: commercial.SecurityRequested, Amount: fields.Amount, Currency: fields.Currency, Beneficiary: fields.Beneficiary,
			ReturnableKey: fields.ReturnableKey}
		r.store.EXPECT().InsertSecurity(gomock.Any(), want).Return(nil)
		stored := want
		stored.RecordVersion = 1
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(stored, nil)

		got, replayed, err := r.svc.Create(context.Background(), r.id, nil, r.tender, in)

		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, stored, got)
		require.Equal(t, []string{commercial.EntrySecurityRecordMoved}, r.entryTypes())
		assert.Equal(t, commercial.SecurityMovedFacts(want, "", commercial.SecurityRequested), r.entries[0].Payload)
		assert.Equal(t, r.tender, r.entries[0].ChainKey, "the entry joins the Tender's chain")
		assert.Equal(t, evidence.ActorPerson, r.entries[0].Actor.Kind)
		assert.Equal(t, r.id.UserID, r.entries[0].Actor.SubjectID)
		assert.Empty(t, r.events)
	})
	t.Run("a repeated key answers the first record before any check", func(t *testing.T) {
		r := newSecRig(t)
		key := &write.Key{Value: "k-1", Fingerprint: "f-1"}
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "f-1",
			Result: &idempotency.Result{Status: 201, Type: "security", ID: r.sec}}, nil)
		first := r.record(commercial.SecurityBidBond, commercial.SecurityRequested)
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(first, nil)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender}, nil)
		got, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, first, got)
		assert.Empty(t, r.entries)
	})
	t.Run("a repeated key whose record is gone fails", func(t *testing.T) {
		r := newSecRig(t)
		key := &write.Key{Value: "k-1", Fingerprint: "f-1"}
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "f-1",
			Result: &idempotency.Result{Status: 201, Type: "security", ID: r.sec}}, nil)
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(commercial.Security{}, commercial.ErrNotFound)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender}, nil)
		_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		assertCode(t, err, errcode.SecurityNotFound)
	})
	t.Run("a key used with another body is refused", func(t *testing.T) {
		r := newSecRig(t)
		key := &write.Key{Value: "k-1", Fingerprint: "f-1"}
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "other"}, nil)
		_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		assertCode(t, err, errcode.IdempotencyKeyReused)
	})
	t.Run("a new key is claimed and completed in the effect transaction", func(t *testing.T) {
		r := newSecRig(t)
		key := &write.Key{Value: "k-2", Fingerprint: "f-2"}
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-2").Return(nil, nil)
		r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-2", "f-2", gomock.Any()).Return(nil, nil)
		r.keys.EXPECT().Complete(gomock.Any(), r.id.TenantID, "k-2", idempotency.Result{Status: 201, Type: "security", ID: r.sec}).Return(nil)
		open := r.writer(lifecycle.StateActive, false)
		r.locked(open)
		r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).Return(nil)
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(r.record(commercial.SecurityBidBond, commercial.SecurityRequested), nil)
		_, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		require.NoError(t, err)
		assert.False(t, replayed)
	})

	refusals := []struct {
		name  string
		setup func(r *secRig)
		in    NewSecurity
		want  errcode.Code
		raw   error
	}{
		{name: "a caller outside Tender/BD", in: in, want: errcode.RoleInsufficient, setup: func(r *secRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{State: lifecycle.StateActive}, nil)
			r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		}},
		{name: "a caller without edit standing", in: in, want: errcode.GrantLevelInsufficient, setup: func(r *secRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		}},
		{name: "a closed Tender", in: in, want: errcode.TenderClosed, setup: func(r *secRig) { r.writer(lifecycle.StateLost, false) }},
		{name: "a Tender closed by the time it is locked", in: in, want: errcode.TenderClosed, setup: func(r *secRig) {
			r.writer(lifecycle.StateActive, false)
			r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateLapsed})
		}},
		{name: "an amount without a currency", want: errcode.ValidationFailed, in: NewSecurity{Kind: commercial.SecurityBidBond,
			Fields: commercial.SecurityFields{Amount: secStr("5.00")}}, setup: func(r *secRig) { r.writer(lifecycle.StateActive, false) }},
		{name: "the Tender lock fails", in: in, raw: down, setup: func(r *secRig) {
			r.writer(lifecycle.StateActive, false)
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		}},
		{name: "the insert fails", in: in, raw: down, setup: func(r *secRig) {
			r.locked(r.writer(lifecycle.StateActive, false))
			r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).Return(down)
		}},
		{name: "the evidence entry fails", in: in, raw: down, setup: func(r *secRig) {
			r.entryErr = down
			r.locked(r.writer(lifecycle.StateActive, false))
			r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).Return(nil)
		}},
		{name: "the record cannot be read back", in: in, raw: down, setup: func(r *secRig) {
			r.locked(r.writer(lifecycle.StateActive, false))
			r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).Return(nil)
			r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(commercial.Security{}, down)
		}},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			tc.setup(r)
			_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, tc.in)
			if tc.raw != nil {
				assert.ErrorIs(t, err, tc.raw)
			} else {
				assertCode(t, err, tc.want)
			}
			if tc.name != "the record cannot be read back" {
				assert.Empty(t, r.events)
			}
		})
	}
}

func TestSecuritiesUpdate(t *testing.T) {
	down := errors.New("database down")
	patch := commercial.SecurityFields{Beneficiary: secStr("New client"), DueOn: secStr("2027-02-01")}

	t.Run("the named fields are written and nothing else moves", func(t *testing.T) {
		r := newSecRig(t)
		r.locked(r.writer(lifecycle.StateActive, false))
		cur := r.record(commercial.SecurityPerformanceBond, commercial.SecurityReceived)
		cur.Amount, cur.Currency, cur.Beneficiary = secStr("10.00"), secStr("AED"), secStr("Old client")
		r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(cur, nil)
		merged := cur
		merged.Beneficiary, merged.DueOn = patch.Beneficiary, patch.DueOn
		r.store.EXPECT().UpdateSecurityDetails(gomock.Any(), r.id.TenantID, int64(4), merged).Return(nil)
		after := merged
		after.RecordVersion = 5
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(after, nil)

		got, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, patch)

		require.NoError(t, err)
		assert.Equal(t, after, got)
		assert.Empty(t, r.entries, "an update appends no evidence (§5.2.6.2.4)")
		assert.Empty(t, r.events)
	})

	refusals := []struct {
		name   string
		status commercial.SecurityStatus
		other  func(s *commercial.Security)
		lockEr error
		state  lifecycle.State
		fields commercial.SecurityFields
		want   errcode.Code
		raw    error
		write  error
	}{
		{name: "a released record", status: commercial.SecurityReleased, want: errcode.SecurityStateInvalid},
		{name: "an expired record", status: commercial.SecurityExpired, want: errcode.SecurityStateInvalid},
		{name: "a cancelled record", status: commercial.SecurityCancelled, want: errcode.SecurityStateInvalid},
		{name: "a stale record version", status: commercial.SecurityReceived, other: func(s *commercial.Security) { s.RecordVersion = 9 },
			want: errcode.OptimisticLockConflict},
		{name: "a record of another Tender", status: commercial.SecurityReceived, other: func(s *commercial.Security) { s.TenderID = uuid.New() },
			want: errcode.SecurityNotFound},
		{name: "a missing record", status: commercial.SecurityReceived, lockEr: commercial.ErrNotFound, want: errcode.SecurityNotFound},
		{name: "the lock fails", status: commercial.SecurityReceived, lockEr: down, raw: down},
		{name: "a currency without an amount", status: commercial.SecurityReceived, fields: commercial.SecurityFields{Currency: secStr("USD")},
			want: errcode.ValidationFailed},
		{name: "the write fails", status: commercial.SecurityReceived, write: down, raw: down},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.locked(r.writer(lifecycle.StateActive, false))
			cur := r.record(commercial.SecurityBidBond, tc.status)
			if tc.other != nil {
				tc.other(&cur)
			}
			if tc.lockEr != nil {
				cur = commercial.Security{}
			}
			r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(cur, tc.lockEr)
			f := patch
			if tc.fields != (commercial.SecurityFields{}) {
				f = tc.fields
			}
			if tc.write != nil {
				r.store.EXPECT().UpdateSecurityDetails(gomock.Any(), r.id.TenantID, int64(4), gomock.Any()).Return(tc.write)
			}
			_, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, f)
			if tc.raw != nil {
				assert.ErrorIs(t, err, tc.raw)
			} else {
				assertCode(t, err, tc.want)
			}
		})
	}
	t.Run("a closed Tender takes no update", func(t *testing.T) {
		r := newSecRig(t)
		r.writer(lifecycle.StateLost, false)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, patch)
		assertCode(t, err, errcode.TenderClosed)
	})
	t.Run("a Tender closed by the time it is locked", func(t *testing.T) {
		r := newSecRig(t)
		r.writer(lifecycle.StateActive, false)
		r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateWithdrawn})
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, patch)
		assertCode(t, err, errcode.TenderClosed)
	})
	t.Run("a caller without edit standing on a restricted Tender", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, patch)
		assertCode(t, err, errcode.GrantLevelInsufficient)
	})
	t.Run("a caller outside Tender/BD", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{State: lifecycle.StateActive}, nil)
		r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, patch)
		assertCode(t, err, errcode.RoleInsufficient)
	})
	t.Run("the record cannot be read back", func(t *testing.T) {
		r := newSecRig(t)
		r.locked(r.writer(lifecycle.StateActive, false))
		r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(r.record(commercial.SecurityBidBond, commercial.SecurityReceived), nil)
		r.store.EXPECT().UpdateSecurityDetails(gomock.Any(), r.id.TenantID, int64(4), gomock.Any()).Return(nil)
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(commercial.Security{}, down)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, r.sec, 4, patch)
		assert.ErrorIs(t, err, down)
	})
}

// secMove is one run of the status route against a record in the given state.
type secMove struct {
	kind    commercial.SecurityKind
	from    commercial.SecurityStatus
	due     bool
	version int64
	to      commercial.SecurityStatus
	doc     *uuid.UUID
	valid   *string
	state   lifecycle.State
}

func (r *secRig) run(m secMove) (commercial.Security, error) {
	cur := r.record(m.kind, m.from)
	cur.ReleaseDue = m.due
	r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(cur, nil)
	version := m.version
	if version == 0 {
		version = 4
	}
	return r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, version, SecurityMove{To: m.to, DocumentID: m.doc, ValidUntil: m.valid})
}

func (r *secRig) filedDoc() {
	r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.doc).Return(documents.Version{ID: r.doc, TenderID: &r.tender, ScanState: documents.ScanClean}, nil)
}

func TestSecuritiesSetStatusMoves(t *testing.T) {
	later := secStr("2027-06-30")
	cases := []struct {
		name    string
		m       secMove
		filed   bool
		entries []string
	}{
		{name: "requested to received files the instrument", filed: true, entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, valid: later}},
		{name: "validity ending today is accepted", filed: true, entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, valid: secStr(secToday)}},
		{name: "received to submitted hands it to the client", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityReceived, to: commercial.SecuritySubmitted}},
		{name: "requested to cancelled records the cancellation", entries: []string{commercial.EntrySecurityCancelled},
			m: secMove{kind: commercial.SecurityPerformanceBond, from: commercial.SecurityRequested, to: commercial.SecurityCancelled}},
		{name: "a bid bond whose release is due is released", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecuritySubmitted, due: true, to: commercial.SecurityReleased}},
		{name: "a performance bond is released from received", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityPerformanceBond, from: commercial.SecurityReceived, to: commercial.SecurityReleased}},
		{name: "an insurance is released from submitted", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityInsuranceCertificate, from: commercial.SecuritySubmitted, to: commercial.SecurityReleased}},
		{name: "a retention bond is released from extension_requested", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityRetentionBond, from: commercial.SecurityExtensionRequested, to: commercial.SecurityReleased}},
		{name: "a guarantee is released from extended", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityAdvancePaymentGuarantee, from: commercial.SecurityExtended, to: commercial.SecurityReleased}},
		{name: "a release on a Tender that is lost stays allowed", entries: []string{commercial.EntrySecurityRecordMoved},
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityReceived, due: true, to: commercial.SecurityReleased,
				state: lifecycle.StateLost}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			state := tc.m.state
			if state == "" {
				state = lifecycle.StateActive
			}
			r.locked(r.writer(state, false))
			var doc *uuid.UUID
			var valid *string
			if tc.filed {
				doc, valid = &r.doc, tc.m.valid
				tc.m.doc = doc
				r.filedDoc()
				r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, []uuid.UUID{r.doc}).Return(nil)
			}
			r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), tc.m.to, doc, valid).Return(nil)
			after := r.record(tc.m.kind, tc.m.to)
			r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(after, nil)

			got, err := r.run(tc.m)

			require.NoError(t, err)
			assert.Equal(t, after, got)
			assert.Equal(t, tc.entries, r.entryTypes())
			from := commercial.Security{ID: r.sec, Kind: tc.m.kind}
			want := commercial.SecurityMovedFacts(from, tc.m.from, tc.m.to)
			if tc.m.to == commercial.SecurityCancelled {
				want = commercial.SecurityCancelledFacts(from)
			}
			assert.Equal(t, want, r.entries[0].Payload)
			assert.Empty(t, r.events, "only an amendment announces a date")
		})
	}
}

func TestSecuritiesSetStatusAmendment(t *testing.T) {
	later := secStr("2027-06-30")
	dept := uuid.New()
	holder := uuid.New()

	amend := func(t *testing.T, restricted bool) (*secRig, commercial.Security) {
		t.Helper()
		r := newSecRig(t)
		open := r.writer(lifecycle.StateActive, restricted)
		if restricted {
			r.tenders.EXPECT().Holders(gomock.Any(), open, r.id.UserID).Return([]uuid.UUID{holder})
		} else {
			r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.id.TenantID, r.tender).Return([]uuid.UUID{dept}, nil)
		}
		r.locked(open)
		r.filedDoc()
		r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, []uuid.UUID{r.doc}).Return(nil)
		r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityExtended, &r.doc, later).Return(nil)
		after := r.record(commercial.SecurityBidBond, commercial.SecurityExtended)
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(after, nil)
		got, err := r.run(secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityExtensionRequested, to: commercial.SecurityExtended,
			doc: &r.doc, valid: later})
		require.NoError(t, err)
		return r, got
	}

	t.Run("an amendment on an ordinary Tender tells the working departments", func(t *testing.T) {
		r, _ := amend(t, false)
		assert.Equal(t, []string{commercial.EntrySecurityRecordMoved}, r.entryTypes())
		require.Len(t, r.events, 1)
		ev := r.events[0]
		assert.Equal(t, lifecycle.EventDeadlineMoved, ev.Type)
		assert.Equal(t, r.id.TenantID, ev.TenantID)
		assert.Equal(t, r.tender, ev.OrderingKey)
		assert.Equal(t, r.tender.String(), ev.Subject)
		p := ev.Payload.(map[string]any)
		assert.Equal(t, r.tender, p["tender_id"])
		assert.Equal(t, "security_validity", p["deadline_kind"])
		assert.Equal(t, "security_amendment", p["source"])
		assert.Equal(t, r.sec, p["subject_id"])
		assert.Equal(t, r.sec, p["caused_by_id"])
		assert.Equal(t, time.Date(2027, 3, 1, 23, 59, 59, 0, time.UTC), p["previous_at"], "the old validity end is the end of its day")
		assert.Equal(t, time.Date(2027, 6, 30, 23, 59, 59, 0, time.UTC), p["new_at"])
		assert.Equal(t, time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), p["occurred_at"])
		assert.Equal(t, []map[string]any{{"kind": "department", "id": dept.String()}}, p["recipients"])
	})
	t.Run("an amendment on a restricted Tender tells the grant holders", func(t *testing.T) {
		r, _ := amend(t, true)
		require.Len(t, r.events, 1)
		p := r.events[0].Payload.(map[string]any)
		assert.Equal(t, []map[string]any{{"kind": "user", "id": holder.String()}}, p["recipients"])
	})

	t.Run("a record with no stored validity end announces no previous date", func(t *testing.T) {
		r := newSecRig(t)
		open := r.writer(lifecycle.StateActive, false)
		r.locked(open)
		r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.id.TenantID, r.tender).Return([]uuid.UUID{dept}, nil)
		r.filedDoc()
		r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil)
		r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityExtended, &r.doc, later).Return(nil)
		r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(r.record(commercial.SecurityBidBond, commercial.SecurityExtended), nil)
		cur := r.record(commercial.SecurityBidBond, commercial.SecurityExtensionRequested)
		cur.ValidUntil = nil
		r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(cur, nil)
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityExtended, DocumentID: &r.doc, ValidUntil: later})
		require.NoError(t, err)
		require.Len(t, r.events, 1)
		assert.NotContains(t, r.events[0].Payload.(map[string]any), "previous_at")
	})
	t.Run("a stored validity end that is no date cannot be announced", func(t *testing.T) {
		r := newSecRig(t)
		r.locked(r.writer(lifecycle.StateActive, false))
		r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.id.TenantID, r.tender).Return([]uuid.UUID{dept}, nil)
		r.filedDoc()
		r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil)
		r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityExtended, &r.doc, later).Return(nil)
		cur := r.record(commercial.SecurityBidBond, commercial.SecurityExtensionRequested)
		cur.ValidUntil = secStr("2027-02-30")
		r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(cur, nil)
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityExtended, DocumentID: &r.doc, ValidUntil: later})
		require.Error(t, err)
		assert.Empty(t, r.events)
	})
	t.Run("a new validity end that is no date cannot be announced", func(t *testing.T) {
		r := newSecRig(t)
		r.locked(r.writer(lifecycle.StateActive, false))
		r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.id.TenantID, r.tender).Return([]uuid.UUID{dept}, nil)
		r.filedDoc()
		r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil)
		bad := secStr("2027-13-45")
		r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityExtended, &r.doc, bad).Return(nil)
		r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(r.record(commercial.SecurityBidBond, commercial.SecurityExtensionRequested), nil)
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityExtended, DocumentID: &r.doc, ValidUntil: bad})
		require.Error(t, err)
		assert.Empty(t, r.events)
	})

	failures := []struct {
		name  string
		setup func(r *secRig, open lifecycle.Tender)
	}{
		{name: "the working departments cannot be read", setup: func(r *secRig, open lifecycle.Tender) {
			r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.id.TenantID, r.tender).Return(nil, errors.New("down"))
		}},
		{name: "the event cannot be enqueued", setup: func(r *secRig, open lifecycle.Tender) {
			r.enqueueEr = errors.New("down")
			r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.id.TenantID, r.tender).Return([]uuid.UUID{dept}, nil)
		}},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			open := r.writer(lifecycle.StateActive, false)
			r.locked(open)
			r.filedDoc()
			r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).Return(nil)
			r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityExtended, &r.doc, later).Return(nil)
			tc.setup(r, open)
			_, err := r.run(secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityExtensionRequested, to: commercial.SecurityExtended,
				doc: &r.doc, valid: later})
			require.Error(t, err)
			assert.Empty(t, r.events)
		})
	}
}

func TestSecuritiesSetStatusRefusals(t *testing.T) {
	later := secStr("2027-06-30")
	someDoc := uuid.New()
	cases := []struct {
		name  string
		m     secMove
		want  errcode.Code
		setup func(r *secRig, m *secMove)
	}{
		{name: "a move the route does not make", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecuritySubmitted}},
		{name: "a replay of the move after it committed", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecuritySubmitted, to: commercial.SecuritySubmitted}},
		{name: "a released record is terminal", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityReleased, due: true, to: commercial.SecurityReleased}},
		{name: "an expired record is not revived by an amendment", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityExpired, to: commercial.SecurityExtended}},
		{name: "a received record is not cancelled", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityReceived, to: commercial.SecurityCancelled}},
		{name: "a bid bond whose release is not due", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecuritySubmitted, to: commercial.SecurityReleased}},
		{name: "a stale record version", want: errcode.OptimisticLockConflict,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityReceived, version: 3, to: commercial.SecuritySubmitted}},
		{name: "the stale version of a replay still answers the state", want: errcode.SecurityStateInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecuritySubmitted, version: 3, to: commercial.SecuritySubmitted}},
		{name: "received without a validity end", want: errcode.SecurityValidityRequired,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc}},
		{name: "received with a validity end before today", want: errcode.SecurityValidityRequired,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc,
				valid: secStr("2026-12-13")}},
		{name: "extended with a validity end that is not later", want: errcode.SecurityValidityRequired,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityExtensionRequested, to: commercial.SecurityExtended, doc: &someDoc,
				valid: secStr("2027-03-01")}},
		{name: "received without a document", want: errcode.DocumentReferenceInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, valid: later}},
		{name: "a document that does not exist", want: errcode.DocumentReferenceInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc, valid: later},
			setup: func(r *secRig, m *secMove) {
				r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, someDoc).Return(documents.Version{}, documents.ErrNotFound)
			}},
		{name: "a document of another Tender", want: errcode.DocumentReferenceInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc, valid: later},
			setup: func(r *secRig, m *secMove) {
				other := uuid.New()
				r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, someDoc).Return(documents.Version{ID: someDoc, TenderID: &other}, nil)
			}},
		{name: "a tenant-level document", want: errcode.DocumentReferenceInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc, valid: later},
			setup: func(r *secRig, m *secMove) {
				r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, someDoc).Return(documents.Version{ID: someDoc}, nil)
			}},
		{name: "a deleted document", want: errcode.DocumentReferenceInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc, valid: later},
			setup: func(r *secRig, m *secMove) {
				at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, someDoc).Return(documents.Version{ID: someDoc, TenderID: &r.tender, DeletedAt: &at}, nil)
			}},
		{name: "a document still being scanned", want: errcode.DocumentScanPending,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc, valid: later},
			setup: func(r *secRig, m *secMove) {
				r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, someDoc).Return(documents.Version{ID: someDoc, TenderID: &r.tender, ScanState: documents.ScanPending}, nil)
			}},
		{name: "a purged document", want: errcode.DocumentReferenceInvalid,
			m: secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, doc: &someDoc, valid: later},
			setup: func(r *secRig, m *secMove) {
				at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, someDoc).Return(documents.Version{ID: someDoc, TenderID: &r.tender, PurgedAt: &at}, nil)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.locked(r.writer(lifecycle.StateActive, false))
			if tc.setup != nil {
				tc.setup(r, &tc.m)
			}
			_, err := r.run(tc.m)
			assertCode(t, err, tc.want)
			assert.Empty(t, r.entries, "a refused move leaves no evidence")
			assert.Empty(t, r.events)
		})
	}
}

func TestSecuritiesSetStatusFailures(t *testing.T) {
	down := errors.New("database down")
	later := secStr("2027-06-30")
	filing := secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityReceived, valid: later}

	cases := []struct {
		name  string
		setup func(r *secRig, m *secMove)
	}{
		{name: "the document cannot be read", setup: func(r *secRig, m *secMove) {
			m.doc = &r.doc
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.doc).Return(documents.Version{}, down)
		}},
		{name: "the status cannot be written", setup: func(r *secRig, m *secMove) {
			m.doc = &r.doc
			r.filedDoc()
			r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityReceived, &r.doc, later).Return(down)
		}},
		{name: "the evidence cannot be appended", setup: func(r *secRig, m *secMove) {
			m.doc = &r.doc
			r.entryErr = down
			r.filedDoc()
			r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityReceived, &r.doc, later).Return(nil)
		}},
		{name: "the document cannot be marked cited", setup: func(r *secRig, m *secMove) {
			m.doc = &r.doc
			r.filedDoc()
			r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityReceived, &r.doc, later).Return(nil)
			r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, []uuid.UUID{r.doc}).Return(down)
		}},
		{name: "the record cannot be read back", setup: func(r *secRig, m *secMove) {
			m.doc = &r.doc
			r.filedDoc()
			r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityReceived, &r.doc, later).Return(nil)
			r.docs.EXPECT().MarkCited(gomock.Any(), r.id.TenantID, r.tender, []uuid.UUID{r.doc}).Return(nil)
			r.store.EXPECT().GetSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(commercial.Security{}, down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.locked(r.writer(lifecycle.StateActive, false))
			m := filing
			tc.setup(r, &m)
			_, err := r.run(m)
			assert.ErrorIs(t, err, down)
		})
	}

	t.Run("the cancellation entry cannot be appended", func(t *testing.T) {
		r := newSecRig(t)
		r.entryErr, r.failEntry = down, commercial.EntrySecurityCancelled
		r.locked(r.writer(lifecycle.StateActive, false))
		r.store.EXPECT().SetSecurityStatus(gomock.Any(), r.id.TenantID, r.sec, int64(4), commercial.SecurityCancelled, nil, nil).Return(nil)
		_, err := r.run(secMove{kind: commercial.SecurityBidBond, from: commercial.SecurityRequested, to: commercial.SecurityCancelled})
		assert.ErrorIs(t, err, down)
		assert.Empty(t, r.entryTypes(), "nothing is appended")
	})
	t.Run("a missing or foreign record", func(t *testing.T) {
		for name, stored := range map[string]struct {
			s   commercial.Security
			err error
		}{
			"missing": {err: commercial.ErrNotFound},
			"foreign": {s: commercial.Security{ID: uuid.New(), TenderID: uuid.New(), Status: commercial.SecurityRequested}},
		} {
			t.Run(name, func(t *testing.T) {
				r := newSecRig(t)
				r.locked(r.writer(lifecycle.StateActive, false))
				r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(stored.s, stored.err)
				_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityCancelled})
				assertCode(t, err, errcode.SecurityNotFound)
			})
		}
	})
	t.Run("the lock of the record fails", func(t *testing.T) {
		r := newSecRig(t)
		r.locked(r.writer(lifecycle.StateActive, false))
		r.store.EXPECT().LockSecurity(gomock.Any(), r.id.TenantID, r.sec).Return(commercial.Security{}, down)
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityCancelled})
		assert.ErrorIs(t, err, down)
	})
	t.Run("the Tender lock fails", func(t *testing.T) {
		r := newSecRig(t)
		r.writer(lifecycle.StateActive, false)
		r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityCancelled})
		assert.ErrorIs(t, err, down)
	})
	t.Run("a caller outside Tender/BD", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{State: lifecycle.StateActive}, nil)
		r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityCancelled})
		assertCode(t, err, errcode.RoleInsufficient)
	})
	t.Run("a caller without edit standing", func(t *testing.T) {
		r := newSecRig(t)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		_, err := r.svc.SetStatus(context.Background(), r.id, r.tender, r.sec, 4, SecurityMove{To: commercial.SecurityCancelled})
		assertCode(t, err, errcode.TenderNotFound)
	})
}
