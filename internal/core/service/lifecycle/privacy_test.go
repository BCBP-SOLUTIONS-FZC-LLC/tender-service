package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// prvRig is the privacy service over mocks. The store keeps the rows it is given, so a case reads back what was filed.
type prvRig struct {
	svc     *Privacy
	store   *lifecyclemocks.MockPrivacyStore
	keys    *mocks.MockIdempotencyStore
	id      identity.Identity
	rows    map[uuid.UUID]lifecycle.PrivacyRequest
	entries []evidence.Draft
	events  []port.Event

	known    bool
	tender   bool
	handover bool
	version  struct{ found, cited bool }
	// replayOf makes the idempotency store answer a completed key with this request.
	replayOf uuid.UUID
}

func newPrvRig(t *testing.T) *prvRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	pass := func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(pass).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &prvRig{
		store: lifecyclemocks.NewMockPrivacyStore(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl), rows: map[uuid.UUID]lifecycle.PrivacyRequest{},
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}, RequestID: "req-1",
			AuthTime: "2026-12-15T09:00:00Z"},
	}
	r.store.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, in lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error) {
			in.State, in.CreatedAt = lifecycle.PrivacyPending, time.Date(2026, 12, 15, 9, 0, 1, 0, time.UTC)
			r.rows[in.ID] = in
			return in, nil
		}).AnyTimes()
	r.store.EXPECT().PrivacyRequest(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, id uuid.UUID) (lifecycle.PrivacyRequest, error) {
			got, ok := r.rows[id]
			if !ok {
				return got, lifecycle.ErrNotFound
			}
			return got, nil
		}).AnyTimes()
	r.store.EXPECT().UserKnown(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return r.known, nil }).AnyTimes()
	r.store.EXPECT().TenderExists(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return r.tender, nil }).AnyTimes()
	r.store.EXPECT().HandoverExists(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return r.handover, nil }).AnyTimes()
	r.store.EXPECT().VersionCited(gomock.Any(), r.id.TenantID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (bool, bool, error) {
			return r.version.cited, r.version.found, nil
		}).AnyTimes()
	r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	r.keys.EXPECT().Complete(gomock.Any(), r.id.TenantID, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string) (*idempotency.Record, error) {
			if r.replayOf == uuid.Nil {
				return nil, nil
			}
			return &idempotency.Record{Fingerprint: "fp", Result: &idempotency.Result{Status: 202, Type: resultPrivacyRequest, ID: r.replayOf}}, nil
		}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d, Seq: int64(len(r.entries))}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		return nil
	}).AnyTimes()
	r.svc = NewPrivacy(PrivacyDeps{Tx: tx, Store: r.store, Evidence: log, Outbox: outbox, Writes: write.NewRunner(tx, r.keys)})
	return r
}

func prvKey() *write.Key { return &write.Key{Value: "k-" + uuid.NewString(), Fingerprint: "fp"} }

func prvPtr[T any](v T) *T { return &v }

func TestRequestErasureFilesTheRequest(t *testing.T) {
	user, tender, entry, version := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	cases := []struct {
		name  string
		in    lifecycle.ErasureInput
		setup func(*prvRig)
		check func(*testing.T, *prvRig, lifecycle.PrivacyRequest)
	}{
		{
			name:  "a user the evidence log knows",
			in:    lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &user, Basis: lifecycle.BasisDataSubject, Reference: "TICKET-1"},
			setup: func(r *prvRig) { r.known = true },
			check: func(t *testing.T, _ *prvRig, got lifecycle.PrivacyRequest) {
				assert.Equal(t, user, *got.SubjectUserID)
			},
		},
		{
			name: "a partner contact of a Tender the tenant holds",
			in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectContact, OwnerKind: prvPtr(lifecycle.OwnerTenderPartner), OwnerID: &tender,
				EntryID: &entry, Basis: lifecycle.BasisLegalInstruction, Reference: "TICKET-2"},
			setup: func(r *prvRig) { r.tender = true },
			check: func(t *testing.T, _ *prvRig, got lifecycle.PrivacyRequest) {
				assert.Equal(t, entry, *got.ContactEntryID)
				assert.Equal(t, entry, got.SubjectID())
			},
		},
		{
			name: "an uncited version of a Tender",
			in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &tender, DocumentVersionID: &version,
				LegalDeterminationRef: prvPtr("LEGAL-9"), Basis: lifecycle.BasisLegalInstruction, Reference: "TICKET-3"},
			setup: func(r *prvRig) { r.version.found = true },
			check: func(t *testing.T, _ *prvRig, got lifecycle.PrivacyRequest) {
				assert.Equal(t, version, *got.DocumentVersionID)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newPrvRig(t)
			c.setup(r)

			got, replayed, err := r.svc.RequestErasure(context.Background(), r.id, prvKey(), c.in)

			require.NoError(t, err)
			assert.False(t, replayed)
			assert.Equal(t, lifecycle.PrivacyPending, got.State)
			assert.Equal(t, lifecycle.PrivacyKindErasure, got.Kind)
			assert.Equal(t, r.id.UserID, got.RequestedBy)
			c.check(t, r, got)
			require.Len(t, r.entries, 1, "the entry is appended in the effect transaction")
			assert.Equal(t, lifecycle.EntryErasureRequested, r.entries[0].EntryType)
			assert.Equal(t, r.id.TenantID, r.entries[0].ChainKey, "the entry is in the tenant chain")
			assert.Equal(t, "2026-12-15T09:00:00Z", r.entries[0].Payload["auth_time"], "x-auth-time is recorded as received")
			require.Len(t, r.events, 1)
			assert.Equal(t, lifecycle.EventErasureRequested, r.events[0].Type)
			assert.Equal(t, got.ID, r.events[0].Payload.(map[string]any)["request_id"])
		})
	}
}

func TestRequestErasureOfAHandoverSender(t *testing.T) {
	r := newPrvRig(t)
	r.handover = true
	handover, entry := uuid.New(), uuid.New()

	got, _, err := r.svc.RequestErasure(context.Background(), r.id, prvKey(), lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectContact,
		OwnerKind: prvPtr(lifecycle.OwnerHandoverSender), OwnerID: &handover, EntryID: &entry, Basis: lifecycle.BasisDataSubject, Reference: "T-9"})

	require.NoError(t, err)
	assert.Equal(t, lifecycle.PrivacyPending, got.State)
	assert.Equal(t, &handover, got.ContactOwnerID)
}

func TestRequestErasureRefusals(t *testing.T) {
	user, tender, entry, version := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	userIn := lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &user, Basis: lifecycle.BasisDataSubject, Reference: "T-1"}
	partner := lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectContact, OwnerKind: prvPtr(lifecycle.OwnerTenderPartner), OwnerID: &tender,
		EntryID: &entry, Basis: lifecycle.BasisDataSubject, Reference: "T-2"}
	sender := partner
	sender.OwnerKind = prvPtr(lifecycle.OwnerHandoverSender)
	versionIn := lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &tender, DocumentVersionID: &version,
		LegalDeterminationRef: prvPtr("L-1"), Basis: lifecycle.BasisLegalInstruction, Reference: "T-3"}
	cases := []struct {
		name   string
		in     lifecycle.ErasureInput
		roles  []string
		setup  func(*prvRig)
		want   errcode.Code
		fields []string
	}{
		{name: "an unknown user", in: userIn, want: errcode.ErasureSubjectUnknown},
		{name: "a partner of an unknown Tender", in: partner, want: errcode.ErasureSubjectUnknown},
		{name: "the sender of an unknown handover", in: sender, setup: func(r *prvRig) { r.tender = true }, want: errcode.ErasureSubjectUnknown},
		{name: "a version the Tender does not hold", in: versionIn, want: errcode.ErasureSubjectUnknown},
		{name: "a cited version", in: versionIn, setup: func(r *prvRig) { r.version.found, r.version.cited = true, true }, want: errcode.ErasureRefusedCited},
		{name: "a caller who is no Tenant Admin", in: userIn, roles: []string{identity.RoleTenderAdmin}, want: errcode.RoleInsufficient},
		{name: "a body with a field the kind does not use", in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &user, TenderID: &tender,
			Basis: lifecycle.BasisDataSubject, Reference: "T-4"}, want: errcode.ValidationFailed, fields: []string{"tender_id"}},
		{name: "a body with no reference or basis", in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &user}, want: errcode.ValidationFailed,
			fields: []string{"basis", "reference"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newPrvRig(t)
			if c.setup != nil {
				c.setup(r)
			}
			if c.roles != nil {
				r.id.Roles = c.roles
			}

			_, _, err := r.svc.RequestErasure(context.Background(), r.id, prvKey(), c.in)

			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, c.want, e.Code)
			var fields []string
			for _, f := range e.Fields {
				fields = append(fields, f.Field)
			}
			assert.ElementsMatch(t, c.fields, fields)
			assert.Empty(t, r.rows, "a refused request leaves no row")
			assert.Empty(t, r.entries)
			assert.Empty(t, r.events)
		})
	}
}

func TestRequestErasureReplaysACompletedKey(t *testing.T) {
	r := newPrvRig(t)
	first := lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: r.id.TenantID, Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectUser, Reference: "FIRST"}
	r.rows[first.ID], r.replayOf = first, first.ID

	got, replayed, err := r.svc.RequestErasure(context.Background(), r.id, prvKey(), lifecycle.ErasureInput{})

	require.NoError(t, err, "a replay answers before the body is checked")
	assert.True(t, replayed)
	assert.Equal(t, "FIRST", got.Reference)
	assert.Len(t, r.rows, 1)
	assert.Empty(t, r.entries)
}

func TestRequestSubjectAccessFilesTheRequest(t *testing.T) {
	r := newPrvRig(t)
	user := uuid.New()

	got, _, err := r.svc.RequestSubjectAccess(context.Background(), r.id, prvKey(), lifecycle.SubjectAccessInput{UserID: user, Reference: "SAR-1"})

	require.NoError(t, err)
	assert.Equal(t, lifecycle.PrivacyKindSubjectAccess, got.Kind)
	assert.Equal(t, user, *got.SubjectUserID)
	require.Len(t, r.entries, 1)
	assert.Equal(t, lifecycle.EntrySubjectAccessRequested, r.entries[0].EntryType)
	assert.Equal(t, "2026-12-15T09:00:00Z", r.entries[0].Payload["auth_time"])
	assert.Empty(t, r.events, "a subject access request enqueues no event")
}

func TestRequestSubjectAccessRefusals(t *testing.T) {
	cases := []struct {
		name  string
		in    lifecycle.SubjectAccessInput
		roles []string
		want  errcode.Code
	}{
		{name: "no user", in: lifecycle.SubjectAccessInput{Reference: "R"}, want: errcode.ValidationFailed},
		{name: "a reference that is too long", in: lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: string(make([]rune, 101))}, want: errcode.ValidationFailed},
		{name: "a caller who is no Tenant Admin", in: lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "R"}, roles: []string{identity.RoleTenderAdmin},
			want: errcode.RoleInsufficient},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newPrvRig(t)
			if c.roles != nil {
				r.id.Roles = c.roles
			}

			_, _, err := r.svc.RequestSubjectAccess(context.Background(), r.id, prvKey(), c.in)

			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, c.want, e.Code)
			assert.Empty(t, r.rows)
		})
	}
}

func TestPrivacyGetReadsOnlyItsKind(t *testing.T) {
	r := newPrvRig(t)
	erasure := lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: r.id.TenantID, Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending, Reference: "E"}
	r.rows[erasure.ID] = erasure
	cases := []struct {
		name  string
		kind  string
		id    uuid.UUID
		roles []string
		want  errcode.Code
	}{
		{name: "a request of the kind", kind: lifecycle.PrivacyKindErasure, id: erasure.ID},
		{name: "a request of the other kind", kind: lifecycle.PrivacyKindSubjectAccess, id: erasure.ID, want: errcode.PrivacyRequestNotFound},
		{name: "an unknown request", kind: lifecycle.PrivacyKindErasure, id: uuid.New(), want: errcode.PrivacyRequestNotFound},
		{name: "a caller who is no Tenant Admin", kind: lifecycle.PrivacyKindErasure, id: erasure.ID, roles: []string{identity.RoleTenderAdmin}, want: errcode.RoleInsufficient},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := r.id
			if c.roles != nil {
				id.Roles = c.roles
			}

			got, err := r.svc.Get(context.Background(), id, c.kind, c.id)

			if c.want == (errcode.Code{}) {
				require.NoError(t, err)
				assert.Equal(t, "E", got.Reference)
				return
			}
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, c.want, e.Code)
		})
	}
}

func TestRequestErasureInsertFailureAppendsNothing(t *testing.T) {
	r := newPrvRig(t)
	user := uuid.New()
	failing := lifecyclemocks.NewMockPrivacyStore(gomock.NewController(t))
	failing.EXPECT().UserKnown(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	failing.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).Return(lifecycle.PrivacyRequest{}, errors.New("database down"))
	svc := NewPrivacy(PrivacyDeps{Tx: r.svc.d.Tx, Store: failing, Evidence: r.svc.d.Evidence, Outbox: r.svc.d.Outbox, Writes: r.svc.d.Writes})

	_, _, err := svc.RequestErasure(context.Background(), r.id, prvKey(), lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &user,
		Basis: lifecycle.BasisDataSubject, Reference: "T"})

	require.ErrorContains(t, err, "database down")
	assert.Empty(t, r.entries)
	assert.Empty(t, r.events)
}

func TestRequestSubjectAccessReplaysACompletedKey(t *testing.T) {
	r := newPrvRig(t)
	first := lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: r.id.TenantID, Kind: lifecycle.PrivacyKindSubjectAccess, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectUser, Reference: "FIRST"}
	r.rows[first.ID], r.replayOf = first, first.ID

	got, replayed, err := r.svc.RequestSubjectAccess(context.Background(), r.id, prvKey(), lifecycle.SubjectAccessInput{})

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, "FIRST", got.Reference)
	assert.Empty(t, r.entries)
}

func TestRequestErasureAnswersAStoreFailureOfTheSubjectCheck(t *testing.T) {
	user, tender, version := uuid.New(), uuid.New(), uuid.New()
	partner := lifecycle.OwnerTenderPartner
	cases := []struct {
		name string
		in   lifecycle.ErasureInput
	}{
		{name: "the user check", in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &user, Basis: lifecycle.BasisDataSubject, Reference: "R"}},
		{name: "the Tender check", in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectContact, OwnerKind: &partner, OwnerID: &tender, EntryID: &user,
			Basis: lifecycle.BasisDataSubject, Reference: "R"}},
		{name: "the version check", in: lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &tender, DocumentVersionID: &version,
			LegalDeterminationRef: prvPtr("L"), Basis: lifecycle.BasisLegalInstruction, Reference: "R"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newPrvRig(t)
			store := lifecyclemocks.NewMockPrivacyStore(gomock.NewController(t))
			down := errors.New("database down")
			store.EXPECT().UserKnown(gomock.Any(), gomock.Any(), gomock.Any()).Return(false, down).AnyTimes()
			store.EXPECT().TenderExists(gomock.Any(), gomock.Any(), gomock.Any()).Return(false, down).AnyTimes()
			store.EXPECT().VersionCited(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, false, down).AnyTimes()
			svc := NewPrivacy(PrivacyDeps{Tx: r.svc.d.Tx, Store: store, Evidence: r.svc.d.Evidence, Outbox: r.svc.d.Outbox, Writes: r.svc.d.Writes})

			_, _, err := svc.RequestErasure(context.Background(), r.id, prvKey(), c.in)

			require.ErrorContains(t, err, "database down")
			assert.Empty(t, r.entries)
		})
	}
}

func TestPrivacyReadAnswersAStoreFailure(t *testing.T) {
	r := newPrvRig(t)
	store := lifecyclemocks.NewMockPrivacyStore(gomock.NewController(t))
	store.EXPECT().PrivacyRequest(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.PrivacyRequest{}, errors.New("database down"))
	svc := NewPrivacy(PrivacyDeps{Tx: r.svc.d.Tx, Store: store, Evidence: r.svc.d.Evidence, Outbox: r.svc.d.Outbox, Writes: r.svc.d.Writes})

	_, err := svc.Get(context.Background(), r.id, lifecycle.PrivacyKindErasure, uuid.New())

	require.ErrorContains(t, err, "database down")
}
