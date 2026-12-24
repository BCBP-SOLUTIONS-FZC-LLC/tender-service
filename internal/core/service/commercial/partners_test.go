package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// partnerRig is the partner service over mocks. The crypto is a pass-through that records what it was asked to seal,
// and the store holds one ciphertext, so each case reads back what the service wrote.
type partnerRig struct {
	svc     *Partners
	store   *commercialmocks.MockPartnerStore
	tenders *lifecyclemocks.MockTenderAccess
	keys    *mocks.MockIdempotencyStore
	id      identity.Identity
	tender  uuid.UUID

	// held is the list in the store; nil is a Tender with no partner.
	held *string
	// stale counts the replaces that find the list changed before they match.
	stale   int
	replace int
	sealed  []string
	entries []evidence.Draft
	state   lifecycle.State
	// unknownDeliverable makes the reference check refuse that Deliverable.
	unknownDeliverable uuid.UUID
	// encryptErr and decryptErr fail the key service.
	encryptErr, decryptErr error
}

func newPartnerRig(t *testing.T) *partnerRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &partnerRig{
		store: commercialmocks.NewMockPartnerStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		id: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}, RequestID: "req-1"}, tender: uuid.New(),
		state: lifecycle.StateActive,
	}
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), r.id.TenantID, commercial.TablePartners, r.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
			r.sealed = append(r.sealed, string(plain))
			return "sealed:" + string(plain), r.encryptErr
		}).AnyTimes()
	crypto.EXPECT().Decrypt(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			out := make([][]byte, len(items))
			for i, it := range items {
				assert.Equal(t, commercial.TablePartners, it.Table)
				assert.Equal(t, r.tender, it.RowID)
				out[i] = []byte(it.Ciphertext[len("sealed:"):])
			}
			return out, r.decryptErr
		}).AnyTimes()
	r.store.EXPECT().Protected(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (*string, error) { return r.held, nil }).AnyTimes()
	r.store.EXPECT().Replace(gomock.Any(), r.id.TenantID, r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, prev *string, next string) error {
			r.replace++
			if r.stale > 0 {
				r.stale--
				return commercial.ErrNotFound
			}
			require.Equal(t, r.held, prev, "the write names the list it read")
			r.held = &next
			return nil
		}).AnyTimes()
	r.store.EXPECT().Unknown(gomock.Any(), r.id.TenantID, r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, deliverables, _ []uuid.UUID) ([]uuid.UUID, []uuid.UUID, error) {
			var bad []uuid.UUID
			for _, d := range deliverables {
				if d == r.unknownDeliverable {
					bad = append(bad, d)
				}
			}
			return bad, nil, nil
		}).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d, Seq: int64(len(r.entries))}, nil
	}).AnyTimes()
	r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, identity.Identity, uuid.UUID, access.Level, bool) (lifecycle.Tender, error) {
			return lifecycle.Tender{ID: r.tender, State: r.state}, nil
		}).AnyTimes()
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
			return lifecycle.Tender{ID: r.tender, State: r.state}, nil
		}).AnyTimes()
	r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	r.keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	r.keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	r.keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	r.svc = NewPartners(PartnerDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Crypto: crypto, Evidence: log, Writes: write.NewRunner(tx, r.keys)})
	return r
}

// list reads the list the store holds.
func (r *partnerRig) list(t *testing.T) []commercial.Partner {
	t.Helper()
	got, err := r.svc.List(context.Background(), r.id, r.tender)
	require.NoError(t, err)
	return got.Partners
}

func (r *partnerRig) add(t *testing.T, in NewPartner) commercial.Partner {
	t.Helper()
	p, replayed, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: uuid.NewString(), Fingerprint: "f"}, r.tender, in)
	require.NoError(t, err)
	assert.False(t, replayed)
	return p
}

func share(s string) json.Number { return json.Number(s) }

func TestPartnersAdd_FirstPartner_SealsTheListAndAppendsAnEntryWithoutAName(t *testing.T) {
	r := newPartnerRig(t)
	got := r.add(t, NewPartner{Organisation: "Acme Civil LLC", SharePct: share("40"), Lead: true, ContactName: new("Sam Partner")})

	assert.Equal(t, int64(1), got.EntryVersion)
	assert.Equal(t, "Acme Civil LLC", got.Organisation)
	assert.NotEqual(t, uuid.Nil, got.ID)
	require.NotNil(t, r.held)
	assert.Contains(t, r.sealed[0], "Acme Civil LLC", "the name travels inside the sealed list")
	require.Len(t, r.entries, 1)
	assert.Equal(t, commercial.EntryPartnerRecorded, r.entries[0].EntryType)
	assert.Equal(t, r.tender, r.entries[0].ChainKey)
	assert.Equal(t, got.ID, r.entries[0].Payload["partner_id"])
	raw, _ := json.Marshal(r.entries[0].Payload)
	assert.NotContains(t, string(raw), "Acme", "the entry carries the id and no name")
	assert.NotContains(t, string(raw), "Sam Partner")
}

func TestPartnersAdd_RuleViolations_AnswerPartnerRuleViolatedAndWriteNothing(t *testing.T) {
	cases := map[string]struct {
		first, second NewPartner
	}{
		"a second lead":    {first: NewPartner{Organisation: "A", SharePct: share("30"), Lead: true}, second: NewPartner{Organisation: "B", SharePct: share("20"), Lead: true}},
		"shares above 100": {first: NewPartner{Organisation: "A", SharePct: share("60")}, second: NewPartner{Organisation: "B", SharePct: share("40.01")}},
		"decimals add up":  {first: NewPartner{Organisation: "A", SharePct: share("33.3")}, second: NewPartner{Organisation: "B", SharePct: share("66.8")}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newPartnerRig(t)
			r.add(t, c.first)
			before, entries := *r.held, len(r.entries)
			_, _, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "k2", Fingerprint: "f2"}, r.tender, c.second)
			assertCode(t, err, errcode.PartnerRuleViolated)
			assert.Equal(t, before, *r.held, "the list is unchanged")
			assert.Len(t, r.entries, entries)
		})
	}
}

func TestPartnersAdd_ShareTotalOfExactly100_IsAccepted(t *testing.T) {
	r := newPartnerRig(t)
	r.add(t, NewPartner{Organisation: "A", SharePct: share("33.3")})
	r.add(t, NewPartner{Organisation: "B", SharePct: share("66.7")})
	assert.Len(t, r.list(t), 2)
}

func TestPartnersAdd_RemovedEntries_CountInNeitherRule(t *testing.T) {
	r := newPartnerRig(t)
	lead := r.add(t, NewPartner{Organisation: "A", SharePct: share("70"), Lead: true})
	_, err := r.svc.Remove(context.Background(), r.id, r.tender, lead.ID, lead.EntryVersion)
	require.NoError(t, err)

	r.add(t, NewPartner{Organisation: "B", SharePct: share("90"), Lead: true})
	assert.Len(t, r.list(t), 2, "the removed entry stays in the list")
}

func TestPartnersAdd_ClosedTender_AnswersTenderClosed(t *testing.T) {
	r := newPartnerRig(t)
	r.state = lifecycle.StateLost
	_, _, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.tender, NewPartner{Organisation: "A", SharePct: share("10")})
	assertCode(t, err, errcode.TenderClosed)
	assert.Empty(t, r.sealed)
}

func TestPartnersAdd_CallerWithoutTheRole_IsRefusedBeforeAnythingIsSealed(t *testing.T) {
	r := newPartnerRig(t)
	ctrl := gomock.NewController(t)
	other := lifecyclemocks.NewMockTenderAccess(ctrl)
	other.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
	other.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(errcode.New(errcode.RoleInsufficient, ""))
	r.svc.d.Tenders = other
	r.id.Roles = nil
	_, _, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.tender, NewPartner{Organisation: "A", SharePct: share("10")})
	assertCode(t, err, errcode.RoleInsufficient)
	assert.Empty(t, r.sealed)
}

func TestPartnersAdd_RepeatedKey_AnswersTheFirstPartnerBeforeAnyCheck(t *testing.T) {
	r := newPartnerRig(t)
	first := r.add(t, NewPartner{Organisation: "A", SharePct: share("10")})
	replay := mocks.NewMockIdempotencyStore(gomock.NewController(t))
	replay.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "same").Return(&idempotency.Record{
		Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: "partner", ID: first.ID},
	}, nil)
	r.svc.d.Writes = write.NewRunner(r.svc.d.Tx, replay)
	r.state = lifecycle.StateLost // a check would now refuse

	got, replayed, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "same", Fingerprint: "f"}, r.tender, NewPartner{Organisation: "A", SharePct: share("10")})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first, got)
	assert.Equal(t, 1, r.replace, "nothing was written again")
}

func TestPartnersAdd_FirstRequestCommitsBeforeTheRetrysListRead_AnswersItsPartner(t *testing.T) {
	for name, completed := range map[string]bool{"the key is completed": true, "the key is not completed": false} {
		t.Run(name, func(t *testing.T) {
			r := newPartnerRig(t)
			in := NewPartner{Organisation: "A", SharePct: share("60"), Lead: true}
			first := r.add(t, in)
			committed := r.held
			r.held = nil
			var record *idempotency.Record
			if completed {
				record = &idempotency.Record{Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: "partner", ID: first.ID}}
			}
			keys := mocks.NewMockIdempotencyStore(gomock.NewController(t))
			gomock.InOrder(
				// The first request commits after this lookup and before the list is read.
				keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "same").DoAndReturn(
					func(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
						r.held = committed
						return nil, nil
					}),
				keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "same").Return(record, nil),
			)
			r.svc.d.Writes = write.NewRunner(r.svc.d.Tx, keys)

			got, replayed, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "same", Fingerprint: "f"}, r.tender, in)

			if !completed {
				assertCode(t, err, errcode.PartnerRuleViolated)
				return
			}
			require.NoError(t, err)
			assert.True(t, replayed)
			assert.Equal(t, first, got)
			assert.Len(t, r.list(t), 1, "exactly one entry is stored")
			assert.Equal(t, 1, r.replace)
		})
	}
}

func TestPartnersAdd_KeyCompletedByAConcurrentRequest_AnswersThatRequestsPartner(t *testing.T) {
	r := newPartnerRig(t)
	first := r.add(t, NewPartner{Organisation: "A", SharePct: share("10")})
	race := mocks.NewMockIdempotencyStore(gomock.NewController(t))
	race.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "same").Return(nil, nil)
	race.EXPECT().Claim(gomock.Any(), r.id.TenantID, "same", "f", gomock.Any()).Return(&idempotency.Record{
		Fingerprint: "f", Result: &idempotency.Result{Status: 201, Type: "partner", ID: first.ID},
	}, nil)
	r.svc.d.Writes = write.NewRunner(r.svc.d.Tx, race)

	got, replayed, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "same", Fingerprint: "f"}, r.tender, NewPartner{Organisation: "B", SharePct: share("5")})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first, got, "the partner the other request stored, not the one this request built")
	assert.Equal(t, 1, r.replace, "nothing was written again")
}

func TestPartnersAdd_ListChangedBetweenReadAndWrite_ReadsAgainAndWrites(t *testing.T) {
	r := newPartnerRig(t)
	r.stale = 2
	r.add(t, NewPartner{Organisation: "A", SharePct: share("10")})
	assert.Equal(t, 3, r.replace)
	assert.Len(t, r.list(t), 1)
	assert.Len(t, r.entries, 1, "a lost attempt leaves no entry")
}

func TestPartnersAdd_ListKeepsChanging_AnswersOptimisticLockConflict(t *testing.T) {
	r := newPartnerRig(t)
	r.stale = 100
	_, _, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.tender, NewPartner{Organisation: "A", SharePct: share("10")})
	assertCode(t, err, errcode.OptimisticLockConflict)
	assert.Nil(t, r.held)
}

func TestPartnersAdd_ContributionOfAnotherTender_AnswersValidationFailed(t *testing.T) {
	r := newPartnerRig(t)
	r.unknownDeliverable = uuid.New()
	_, _, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.tender, NewPartner{
		Organisation: "A", SharePct: share("10"), Contributions: []commercial.Contribution{{DeliverableID: &r.unknownDeliverable}},
	})
	assertCode(t, err, errcode.ValidationFailed)
	e, _ := errcode.As(err)
	require.Len(t, e.Fields, 1)
	assert.Equal(t, "contributions[0].deliverable_id", e.Fields[0].Field)
	assert.Nil(t, r.held)
}

func TestPartnersUpdate(t *testing.T) {
	setup := func(t *testing.T) (*partnerRig, commercial.Partner) {
		r := newPartnerRig(t)
		return r, r.add(t, NewPartner{Organisation: "Acme", SharePct: share("40"), Lead: true})
	}
	t.Run("the fields sent change and the entry version rises", func(t *testing.T) {
		r, p := setup(t)
		got, err := r.svc.Update(context.Background(), r.id, r.tender, p.ID, 1, commercial.PartnerPatch{SharePct: new(share("45")), Organisation: new("Acme Group")})
		require.NoError(t, err)
		assert.Equal(t, int64(2), got.EntryVersion)
		assert.Equal(t, "Acme Group", got.Organisation)
		assert.Equal(t, share("45"), got.SharePct)
		assert.True(t, got.Lead, "a field not sent stays")
		last := r.entries[len(r.entries)-1]
		assert.Equal(t, commercial.EntryPartnerChanged, last.EntryType)
		assert.Equal(t, p.ID, last.Payload["partner_id"])
	})
	t.Run("a stale entry version answers a conflict and writes nothing", func(t *testing.T) {
		r, p := setup(t)
		held := *r.held
		_, err := r.svc.Update(context.Background(), r.id, r.tender, p.ID, 7, commercial.PartnerPatch{Lead: new(false)})
		assertCode(t, err, errcode.OptimisticLockConflict)
		assert.Equal(t, held, *r.held)
	})
	t.Run("an unknown partner", func(t *testing.T) {
		r, _ := setup(t)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, uuid.New(), 1, commercial.PartnerPatch{Lead: new(false)})
		assertCode(t, err, errcode.PartnerNotFound)
	})
	t.Run("a Tender with no partner", func(t *testing.T) {
		r := newPartnerRig(t)
		_, err := r.svc.Update(context.Background(), r.id, r.tender, uuid.New(), 1, commercial.PartnerPatch{Lead: new(false)})
		assertCode(t, err, errcode.PartnerNotFound)
	})
	t.Run("a removed partner answers PARTNER_REMOVED even with a stale version", func(t *testing.T) {
		r, p := setup(t)
		_, err := r.svc.Remove(context.Background(), r.id, r.tender, p.ID, 1)
		require.NoError(t, err)
		_, err = r.svc.Update(context.Background(), r.id, r.tender, p.ID, 1, commercial.PartnerPatch{Lead: new(false)})
		assertCode(t, err, errcode.PartnerRemoved)
	})
	t.Run("a share that takes the total above 100", func(t *testing.T) {
		r, p := setup(t)
		r.add(t, NewPartner{Organisation: "B", SharePct: share("50")})
		held := *r.held
		_, err := r.svc.Update(context.Background(), r.id, r.tender, p.ID, 1, commercial.PartnerPatch{SharePct: new(share("50.01"))})
		assertCode(t, err, errcode.PartnerRuleViolated)
		assert.Equal(t, held, *r.held)
	})
	t.Run("a change that breaks a rule", func(t *testing.T) {
		r, _ := setup(t)
		other := r.add(t, NewPartner{Organisation: "B", SharePct: share("20")})
		_, err := r.svc.Update(context.Background(), r.id, r.tender, other.ID, 1, commercial.PartnerPatch{Lead: new(true)})
		assertCode(t, err, errcode.PartnerRuleViolated)
	})
	t.Run("a closed Tender", func(t *testing.T) {
		r, p := setup(t)
		r.state = lifecycle.StateWithdrawn
		_, err := r.svc.Update(context.Background(), r.id, r.tender, p.ID, 1, commercial.PartnerPatch{Lead: new(false)})
		assertCode(t, err, errcode.TenderClosed)
	})
	t.Run("a patch that sends nothing writes nothing", func(t *testing.T) {
		r, p := setup(t)
		replaces := r.replace
		got, err := r.svc.Update(context.Background(), r.id, r.tender, p.ID, 1, commercial.PartnerPatch{})
		require.NoError(t, err)
		assert.Equal(t, p, got)
		assert.Equal(t, replaces, r.replace)
	})
}

func TestPartnersRemove(t *testing.T) {
	r := newPartnerRig(t)
	p := r.add(t, NewPartner{Organisation: "Acme", SharePct: share("40"), Lead: true})

	_, err := r.svc.Remove(context.Background(), r.id, r.tender, p.ID, 9)
	assertCode(t, err, errcode.OptimisticLockConflict)

	got, err := r.svc.Remove(context.Background(), r.id, r.tender, p.ID, 1)
	require.NoError(t, err)
	require.NotNil(t, got.RemovedAt)
	require.NotNil(t, got.RemovedBy)
	assert.Equal(t, r.id.UserID, *got.RemovedBy)
	assert.Equal(t, int64(2), got.EntryVersion)
	assert.Equal(t, commercial.EntryPartnerRemoved, r.entries[len(r.entries)-1].EntryType)

	_, err = r.svc.Remove(context.Background(), r.id, r.tender, p.ID, 2)
	assertCode(t, err, errcode.PartnerRemoved)

	_, err = r.svc.Remove(context.Background(), r.id, r.tender, uuid.New(), 1)
	assertCode(t, err, errcode.PartnerNotFound)
}

func TestPartnersList_ShowsRemovedEntriesAndTheCompanysShare(t *testing.T) {
	r := newPartnerRig(t)
	a := r.add(t, NewPartner{Organisation: "A", SharePct: share("25.5")})
	b := r.add(t, NewPartner{Organisation: "B", SharePct: share("30")})
	_, err := r.svc.Remove(context.Background(), r.id, r.tender, b.ID, 1)
	require.NoError(t, err)

	got, err := r.svc.List(context.Background(), r.id, r.tender)
	require.NoError(t, err)
	require.Len(t, got.Partners, 2)
	assert.Equal(t, a.ID, got.Partners[0].ID)
	assert.NotNil(t, got.Partners[1].RemovedAt)
	assert.Equal(t, share("74.5"), got.CompanyShare)
}

func TestPartnersList_TenderWithNoPartner_AnswersAnEmptyListAndTheWholeShare(t *testing.T) {
	r := newPartnerRig(t)
	got, err := r.svc.List(context.Background(), r.id, r.tender)
	require.NoError(t, err)
	assert.NotNil(t, got.Partners)
	assert.Empty(t, got.Partners)
	assert.Equal(t, share("100"), got.CompanyShare)
}

func TestPartnersList_KeyServiceDown_AnswersTheError(t *testing.T) {
	r := newPartnerRig(t)
	r.add(t, NewPartner{Organisation: "A", SharePct: share("10")})
	down := errors.New("key service down")
	crypto := mocks.NewMockEncrypter(gomock.NewController(t))
	crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
	r.svc.d.Crypto = crypto
	_, err := r.svc.List(context.Background(), r.id, r.tender)
	assert.ErrorIs(t, err, down)
}

func TestPartnersRolesAndActivity_NameOnlyTheEntriesThatAreNotRemoved(t *testing.T) {
	r := newPartnerRig(t)
	lead := r.add(t, NewPartner{Organisation: "A", SharePct: share("50"), Lead: true})
	member := r.add(t, NewPartner{Organisation: "B", SharePct: share("20")})
	gone := r.add(t, NewPartner{Organisation: "C", SharePct: share("10")})
	_, err := r.svc.Remove(context.Background(), r.id, r.tender, gone.ID, 1)
	require.NoError(t, err)

	roles, err := r.svc.PartnerRoles(context.Background(), r.id.TenantID, r.tender)
	require.NoError(t, err)
	assert.Equal(t, []commercial.PartnerRole{{ID: lead.ID, Role: "lead"}, {ID: member.ID, Role: "partner"}}, roles)

	for id, want := range map[uuid.UUID]bool{lead.ID: true, member.ID: true, gone.ID: false, uuid.New(): false} {
		got, err := r.svc.IsActivePartner(context.Background(), r.id.TenantID, r.tender, id)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}

	// The partner list lives in the Tender's commercial row, so no row is no Tender.
	rowless := newPartnerRig(t)
	store := commercialmocks.NewMockPartnerStore(gomock.NewController(t))
	store.EXPECT().Protected(gomock.Any(), rowless.id.TenantID, rowless.tender).Return(nil, commercial.ErrNotFound)
	rowless.svc.d.Store = store
	_, err = rowless.svc.IsActivePartner(context.Background(), rowless.id.TenantID, rowless.tender, lead.ID)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.TenderNotFound, e.Code)
}

func TestPartnersRoles_TenderWithNoPartner_GivesNone(t *testing.T) {
	r := newPartnerRig(t)
	roles, err := r.svc.PartnerRoles(context.Background(), r.id.TenantID, r.tender)
	require.NoError(t, err)
	assert.Empty(t, roles)
}

func TestPartnersWrites_KeyServiceDown_AnswerEncryptionUnavailableAndWriteNothing(t *testing.T) {
	down := errcode.New(errcode.EncryptionUnavailable, "")
	writes := map[string]func(r *partnerRig, p commercial.Partner) error{
		"add": func(r *partnerRig, _ commercial.Partner) error {
			_, _, err := r.svc.Add(context.Background(), r.id, &write.Key{Value: "k2", Fingerprint: "f2"}, r.tender,
				NewPartner{Organisation: "B", SharePct: share("10")})
			return err
		},
		"update": func(r *partnerRig, p commercial.Partner) error {
			_, err := r.svc.Update(context.Background(), r.id, r.tender, p.ID, 1, commercial.PartnerPatch{Lead: new(false)})
			return err
		},
		"remove": func(r *partnerRig, p commercial.Partner) error {
			_, err := r.svc.Remove(context.Background(), r.id, r.tender, p.ID, 1)
			return err
		},
	}
	fails := map[string]func(r *partnerRig){
		"decrypt": func(r *partnerRig) { r.decryptErr = down },
		"encrypt": func(r *partnerRig) { r.encryptErr = down },
	}
	for name, run := range writes {
		for op, fail := range fails {
			t.Run(name+", "+op, func(t *testing.T) {
				r := newPartnerRig(t)
				p := r.add(t, NewPartner{Organisation: "A", SharePct: share("40"), Lead: true})
				held, entries, replaced := *r.held, len(r.entries), r.replace
				fail(r)

				err := run(r, p)

				assertCode(t, err, errcode.EncryptionUnavailable)
				assert.Equal(t, held, *r.held)
				assert.Equal(t, replaced, r.replace)
				assert.Len(t, r.entries, entries)
			})
		}
	}
}

func TestPartnersAdd_HundredEntriesRemovedOnesIncluded_AnswersPartnerRuleViolated(t *testing.T) {
	r := newPartnerRig(t)
	removed := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	list := make(commercial.Partners, 100)
	for i := range list {
		list[i] = commercial.Partner{ID: uuid.New(), Organisation: "Old", SharePct: share("1"), RemovedAt: &removed, EntryVersion: 2}
	}
	plain, err := json.Marshal(list)
	require.NoError(t, err)
	held := "sealed:" + string(plain)
	r.held = &held

	_, _, err = r.svc.Add(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.tender, NewPartner{Organisation: "A", SharePct: share("10")})

	assertCode(t, err, errcode.PartnerRuleViolated)
	assert.Equal(t, held, *r.held)
}
