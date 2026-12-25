package documents

import (
	"context"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// keyed lets the fixture's use cases claim and complete an idempotency key.
func (f *handoverFixture) keyed(t *testing.T) *write.Key {
	t.Helper()
	ctrl := gomock.NewController(t)
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), f.tenant, "k").Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), f.tenant, "k", "fp", nil).Return(nil, nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), f.tenant, "k", gomock.Any()).Return(nil).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f.svc.docs.writes = write.NewRunner(tx, keys)
	return &write.Key{Value: "k", Fingerprint: "fp"}
}

// reads answers the view that a decision or a reopening returns.
func (f *handoverFixture) reads(h lifecycle.Handover) {
	f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil).AnyTimes()
	f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{h.ID}).Return(nil, nil).AnyTimes()
}

func heldVersion(tenant uuid.UUID, n byte) documents.Version {
	id := uuid.UUID{15: n}
	name := "f.pdf"
	at := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
	return documents.Version{ID: id, TenantID: tenant, DocumentID: uuid.New(), VersionNo: 1, Name: &name, ContentHash: "h", ReceivedAt: at}
}

func TestDecideAttachesAHandover(t *testing.T) {
	f := newHandoverFixture(t)
	f.admits()
	key := f.keyed(t)
	h := f.heldHandover(t, lifecycle.HandoverContent{})
	tender := lifecycle.Tender{ID: uuid.New(), TenantID: f.tenant, State: lifecycle.StateActive}
	attached := h
	attached.State, attached.TenderID = lifecycle.HandoverAttached, &tender.ID
	f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
	f.reads(attached)
	f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelEdit, true).Return(tender, nil)
	f.tenders.EXPECT().Holders(gomock.Any(), tender, gomock.Any()).Return(nil)
	f.tenders.EXPECT().Lock(gomock.Any(), f.tenant, tender.ID).Return(tender, nil)
	f.tenders.EXPECT().WorkingDepartments(gomock.Any(), f.tenant, tender.ID).Return(nil, nil).AnyTimes()
	f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
	f.store.EXPECT().Attach(gomock.Any(), f.tenant, h.ID, gomock.Any()).Return(attached, nil)
	second, first := heldVersion(f.tenant, 2), heldVersion(f.tenant, 1)
	first.ObjectKey = documents.HandoverObjectKey(f.tenant, h.ID, first.ID)
	second.ObjectKey = documents.HandoverObjectKey(f.tenant, h.ID, second.ID)
	// A file a person added after the decision takes the Tender's object key and is not one the decision filed.
	later := heldVersion(f.tenant, 3)
	later.ObjectKey = documents.ObjectKey(f.tenant, tender.ID, later.ID)
	held := f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{second, first}, nil)
	f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{second, first, later}, nil).
		AnyTimes().After(held)
	encrypted := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	var filed []uuid.UUID
	f.versions.EXPECT().FileVersion(gomock.Any(), f.tenant, gomock.Any(), tender.ID).DoAndReturn(
		func(_ context.Context, _, vid, tid uuid.UUID) (documents.Version, error) {
			filed = append(filed, vid)
			v := first
			v.ID, v.TenderID = vid, &tid
			if vid == second.ID {
				v.DuplicateOfID = &first.ID
				v.AnnouncedAt, v.EncryptedAt = &encrypted, &encrypted
			}
			return v, nil
		}).Times(2)

	got, replayed, err := f.svc.Decide(context.Background(), f.person(), key, h.ID, HandoverDecision{Decision: DecisionAttach, TenderID: &tender.ID})
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, 2, got.Filed)
	assert.Equal(t, []uuid.UUID{first.ID, second.ID}, filed, "in the order of their ids")
	assert.Equal(t, []string{documents.EntryReceived, documents.EntryDuplicate, lifecycle.EntryHandoverDecided}, f.entryTypes())
	assert.Equal(t, tender.ID, f.entries[2].ChainKey)
	assert.Equal(t, []string{documents.EventAddendumReceived, documents.EventDocumentVersionReceived, documents.EventAddendumReceived}, f.eventTypes())
}

func TestDecideRecordsANewTender(t *testing.T) {
	f := newHandoverFixture(t)
	f.admits()
	key := f.keyed(t)
	sender := "buyer@client.example"
	h := f.heldHandover(t, lifecycle.HandoverContent{Subject: "Bridge", Sender: &sender})
	client, tender, note := uuid.New(), uuid.New(), "call them"
	recorded := h
	recorded.State, recorded.TenderID = lifecycle.HandoverNewTender, &tender
	f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
	f.reads(recorded)
	f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, sender).Return([]uuid.UUID{client}, nil)
	f.intake.EXPECT().CheckClient(gomock.Any(), f.tenant, &client).Return(portlc.Client{ID: client}, nil)
	f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return(nil)
	f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
	who := f.person()
	f.intake.EXPECT().RecordReceived(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, r portlc.ReceivedTender) (lifecycle.Tender, int64, error) {
			assert.Equal(t, "Bridge", r.Input.Title)
			assert.Equal(t, client, *r.Input.ClientID)
			assert.Equal(t, who.UserID, *r.By)
			assert.Equal(t, h.ReceivedAt, r.ReceivedAt)
			return lifecycle.Tender{ID: tender, TenantID: f.tenant, State: lifecycle.StateReceived}, 1, nil
		})
	f.store.EXPECT().RecordNewTender(gomock.Any(), f.tenant, h.ID, portlc.NewTenderLink{TenderID: tender, By: who.UserID}).Return(recorded, nil)
	f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, nil).AnyTimes()
	f.crypto.EXPECT().Encrypt(gomock.Any(), f.tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return("sealed-note", nil).AnyTimes()

	_, _, err := f.svc.Decide(context.Background(), who, key, h.ID, HandoverDecision{Decision: DecisionNewTender, Note: &note})
	require.NoError(t, err)
	require.Equal(t, []string{lifecycle.EntryHandoverDecided}, f.entryTypes())
	assert.Equal(t, evidence.HashText(`{"note":"call them"}`), f.entries[0].Payload["text_sha256"])
	assert.Equal(t, "sealed-note", f.entries[0].Text.Protected)
}

func TestDecideRejectsAHandover(t *testing.T) {
	f := newHandoverFixture(t)
	f.admits()
	key := f.keyed(t)
	h := f.heldHandover(t, lifecycle.HandoverContent{})
	rejected := h
	rejected.State = lifecycle.HandoverRejected
	f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
	f.reads(rejected)
	f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
	who := f.person()
	f.store.EXPECT().Reject(gomock.Any(), f.tenant, h.ID, who.UserID).Return(rejected, nil)
	v := heldVersion(f.tenant, 1)
	f.versions.EXPECT().RetentionDays(gomock.Any(), f.tenant).Return(30, nil)
	f.versions.EXPECT().SoftDeleteHandover(gomock.Any(), f.tenant, h.ID, "handover_rejected", gomock.Any()).Return([]uuid.UUID{v.ID}, nil)
	deleted := "handover_rejected"
	at := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
	v.DeletedAt, v.DeletedReason, v.PurgeDueAt = &at, &deleted, &at
	f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{v}, nil).AnyTimes()

	got, _, err := f.svc.Decide(context.Background(), who, key, h.ID, HandoverDecision{Decision: DecisionReject})
	require.NoError(t, err)
	assert.Equal(t, 1, got.Deleted)
	assert.Equal(t, []string{documents.EntryDeleted, lifecycle.EntryHandoverDecided}, f.entryTypes())
	assert.Equal(t, f.tenant, f.entries[0].ChainKey)
	assert.Empty(t, f.events)
}

func TestDecideRefusals(t *testing.T) {
	ctx := context.Background()
	long := string(make([]byte, 2001))
	tender := uuid.New()

	for _, decision := range []string{DecisionAttach, DecisionNewTender, DecisionReject} {
		t.Run(decision+" by a caller outside Tender and BD reads nothing", func(t *testing.T) {
			f := newHandoverFixture(t)
			f.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(errcode.New(errcode.RoleInsufficient, ""))
			_, _, err := f.svc.Decide(ctx, f.person(), f.keyed(t), uuid.New(), HandoverDecision{Decision: decision, TenderID: &tender})
			assert.Equal(t, errcode.RoleInsufficient, codeFrom(t, err))
		})
	}

	for name, d := range map[string]HandoverDecision{
		"an unknown decision": {Decision: "file"},
		"a long note":         {Decision: DecisionReject, Note: &long},
		"an empty title":      {Decision: DecisionNewTender, Title: new(string)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			_, _, err := f.svc.Decide(ctx, f.person(), f.keyed(t), uuid.New(), d)
			assert.Equal(t, errcode.ValidationFailed, codeFrom(t, err))
		})
	}

	held := func(t *testing.T, state lifecycle.HandoverState) (*handoverFixture, *write.Key, lifecycle.Handover) {
		f := newHandoverFixture(t)
		f.admits()
		h := f.heldHandover(t, lifecycle.HandoverContent{})
		h.State = state
		f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
		return f, f.keyed(t), h
	}

	t.Run("a handover that is not held", func(t *testing.T) {
		f, key, h := held(t, lifecycle.HandoverRejected)
		_, _, err := f.svc.Decide(ctx, f.person(), key, h.ID, HandoverDecision{Decision: DecisionReject})
		assert.Equal(t, errcode.HandoverNotHeld, codeFrom(t, err))
	})
	t.Run("attach without a Tender", func(t *testing.T) {
		f, key, h := held(t, lifecycle.HandoverHeld)
		_, _, err := f.svc.Decide(ctx, f.person(), key, h.ID, HandoverDecision{Decision: DecisionAttach})
		assert.Equal(t, errcode.HandoverTargetInvalid, codeFrom(t, err))
	})
	t.Run("attach to a Tender without standing", func(t *testing.T) {
		f, key, h := held(t, lifecycle.HandoverHeld)
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).
			Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		_, _, err := f.svc.Decide(ctx, f.person(), key, h.ID, HandoverDecision{Decision: DecisionAttach, TenderID: &tender})
		assert.Equal(t, errcode.HandoverTargetInvalid, codeFrom(t, err))
	})
	t.Run("attach to a closed Tender", func(t *testing.T) {
		f, key, h := held(t, lifecycle.HandoverHeld)
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).
			Return(lifecycle.Tender{ID: tender, State: lifecycle.StateLost}, nil)
		_, _, err := f.svc.Decide(ctx, f.person(), key, h.ID, HandoverDecision{Decision: DecisionAttach, TenderID: &tender})
		assert.Equal(t, errcode.TenderClosed, codeFrom(t, err))
	})
	t.Run("a handover decided meanwhile", func(t *testing.T) {
		f, key, h := held(t, lifecycle.HandoverHeld)
		decided := h
		decided.State = lifecycle.HandoverAttached
		f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(decided, nil)
		f.versions.EXPECT().RetentionDays(gomock.Any(), f.tenant).Return(30, nil)
		_, _, err := f.svc.Decide(ctx, f.person(), key, h.ID, HandoverDecision{Decision: DecisionReject})
		assert.Equal(t, errcode.HandoverNotHeld, codeFrom(t, err))
	})
}

func TestReopen(t *testing.T) {
	ctx := context.Background()
	expired, declined := "expired", "declined"

	t.Run("an expired handover is held again with its files", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		h := f.heldHandover(t, lifecycle.HandoverContent{})
		h.State, h.RejectionReason = lifecycle.HandoverRejected, &expired
		f.reads(h)
		v := heldVersion(f.tenant, 1)
		reason := "handover_expired"
		at := time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
		v.DeletedAt, v.DeletedReason = &at, &reason
		f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{v}, nil).AnyTimes()
		f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
		f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, nil)
		f.store.EXPECT().Reopen(gomock.Any(), f.tenant, h.ID, 14).Return(1, nil)

		got, _, err := f.svc.Reopen(ctx, f.person(), key, h.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, got.Restored)
		assert.Equal(t, []string{lifecycle.EntryHandoverReopened, documents.EntryRestored}, f.entryTypes())
	})

	for name, reason := range map[string]*string{"declined": &declined, "held": nil} {
		t.Run("a "+name+" handover is not reopened", func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			key := f.keyed(t)
			h := f.heldHandover(t, lifecycle.HandoverContent{})
			if reason != nil {
				h.State, h.RejectionReason = lifecycle.HandoverRejected, reason
			}
			f.reads(h)
			f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, nil)
			f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, nil).AnyTimes()
			f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
			_, _, err := f.svc.Reopen(ctx, f.person(), key, h.ID)
			assert.Equal(t, errcode.HandoverReopenRefused, codeFrom(t, err))
		})
	}

	t.Run("a refusal of the database is the same refusal", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		h := f.heldHandover(t, lifecycle.HandoverContent{})
		h.State, h.RejectionReason = lifecycle.HandoverRejected, &expired
		f.reads(h)
		f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, nil)
		f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, nil).AnyTimes()
		f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
		f.store.EXPECT().Reopen(gomock.Any(), f.tenant, h.ID, 14).Return(0, lifecycle.ErrReopenRefused)
		_, _, err := f.svc.Reopen(ctx, f.person(), key, h.ID)
		assert.Equal(t, errcode.HandoverReopenRefused, codeFrom(t, err))
	})
}

// A reopening that loses the race for its key finds the first request's row at the claim and answers its count.
func TestReopenDuplicateAtTheClaimAnswersTheFirstCount(t *testing.T) {
	for name, lookup := range map[string]error{"the first answer": nil, "a failed read of it": assert.AnError} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			h := f.heldHandover(t, lifecycle.HandoverContent{})
			f.reads(h)
			f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, nil)
			f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, nil).AnyTimes()
			done := &idempotency.Record{Fingerprint: "fp", Result: &idempotency.Result{Status: 200, ID: h.ID, Count: 3}}
			ctrl := gomock.NewController(t)
			keys, tx := mocks.NewMockIdempotencyStore(ctrl), mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			gomock.InOrder(
				keys.EXPECT().Lookup(gomock.Any(), f.tenant, "k").Return(nil, nil),
				keys.EXPECT().Claim(gomock.Any(), f.tenant, "k", "fp", nil).Return(done, nil),
				keys.EXPECT().Lookup(gomock.Any(), f.tenant, "k").Return(done, lookup),
			)
			f.svc.docs.writes = write.NewRunner(tx, keys)

			got, replayed, err := f.svc.Reopen(context.Background(), f.person(), &write.Key{Value: "k", Fingerprint: "fp"}, h.ID)

			if lookup != nil {
				require.ErrorIs(t, err, lookup)
				return
			}
			require.NoError(t, err)
			assert.True(t, replayed)
			assert.Equal(t, 3, got.Restored)
		})
	}
}

func TestExpireDue(t *testing.T) {
	f := newHandoverFixture(t)
	ctrl := gomock.NewController(t)
	claims := lifecyclemocks.NewMockHandoverClaimer(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), f.tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).Times(2)
	f.svc.WithExpiry(claims, tx)
	matched := uuid.New()
	due := lifecycle.Handover{ID: uuid.New(), TenantID: f.tenant}
	gone := lifecycle.Handover{ID: uuid.New(), TenantID: f.tenant}
	claims.EXPECT().ClaimExpired(gomock.Any(), expiryBatch).Return([]lifecycle.Handover{due, gone}, nil)
	closed := due
	closed.State, closed.MatchedTenderID = lifecycle.HandoverRejected, &matched
	f.store.EXPECT().Expire(gomock.Any(), f.tenant, due.ID).Return(closed, nil)
	f.store.EXPECT().Expire(gomock.Any(), f.tenant, gone.ID).Return(lifecycle.Handover{}, lifecycle.ErrNotFound)
	f.versions.EXPECT().RetentionDays(gomock.Any(), f.tenant).Return(30, nil)
	f.versions.EXPECT().SoftDeleteHandover(gomock.Any(), f.tenant, due.ID, "handover_expired", gomock.Any()).Return(nil, nil)

	n, err := f.svc.ExpireDue(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Equal(t, []string{lifecycle.EntryHandoverDecided}, f.entryTypes())
	assert.Equal(t, matched, f.entries[0].ChainKey)
	assert.Equal(t, "system", f.entries[0].Payload["actor_kind"])
	assert.Equal(t, "expired", f.entries[0].Payload["reason"])

	claims.EXPECT().ClaimExpired(gomock.Any(), expiryBatch).Return(nil, assert.AnError)
	_, err = f.svc.ExpireDue(context.Background())
	assert.ErrorIs(t, err, assert.AnError)
}

func TestDecidePassesOnEveryFailure(t *testing.T) {
	// base answers the reads of a held handover up to its lock.
	base := func(f *handoverFixture, h lifecycle.Handover) []func(error) {
		return []func(error){
			func(err error) { f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, err) },
		}
	}
	decide := func(t *testing.T, f *handoverFixture, h lifecycle.Handover, d HandoverDecision) func() error {
		key := f.keyed(t)
		return func() error {
			_, _, err := f.svc.Decide(context.Background(), f.person(), key, h.ID, d)
			return err
		}
	}
	lock := func(f *handoverFixture, h lifecycle.Handover) func(error) {
		return func(err error) { f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, err) }
	}

	t.Run("attach", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			h := f.heldHandover(t, lifecycle.HandoverContent{})
			tender := lifecycle.Tender{ID: uuid.New(), TenantID: f.tenant, State: lifecycle.StateActive}
			f.tenders.EXPECT().Holders(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			f.tenders.EXPECT().WorkingDepartments(gomock.Any(), f.tenant, tender.ID).Return(nil, nil).AnyTimes()
			v := heldVersion(f.tenant, 1)
			steps := append(base(f, h),
				func(err error) {
					f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelEdit, true).Return(tender, err)
				},
				lock(f, h),
				func(err error) { f.tenders.EXPECT().Lock(gomock.Any(), f.tenant, tender.ID).Return(tender, err) },
				func(err error) { f.store.EXPECT().Attach(gomock.Any(), f.tenant, h.ID, gomock.Any()).Return(h, err) },
				func(err error) {
					f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{v}, err)
				},
				func(err error) {
					filed := v
					filed.TenderID = &tender.ID
					f.versions.EXPECT().FileVersion(gomock.Any(), f.tenant, v.ID, tender.ID).Return(filed, err)
				},
				func(err error) { f.appendErr = err },
				func(err error) { f.enqueueErr = err })
			return steps, decide(t, f, h, HandoverDecision{Decision: DecisionAttach, TenderID: &tender.ID})
		})
	})

	t.Run("new Tender", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			h := f.heldHandover(t, lifecycle.HandoverContent{Subject: "Bridge"})
			client := uuid.New()
			f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return(nil).AnyTimes()
			steps := append(base(f, h),
				func(err error) {
					f.intake.EXPECT().CheckClient(gomock.Any(), f.tenant, &client).Return(portlc.Client{ID: client}, err)
				},
				lock(f, h),
				func(err error) {
					f.intake.EXPECT().RecordReceived(gomock.Any(), gomock.Any()).
						Return(lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateReceived}, int64(1), err)
				},
				func(err error) {
					f.store.EXPECT().RecordNewTender(gomock.Any(), f.tenant, h.ID, gomock.Any()).Return(h, err)
				},
				func(err error) { f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, err) },
				func(err error) { f.appendErr = err })
			return steps, decide(t, f, h, HandoverDecision{Decision: DecisionNewTender, ClientID: &client})
		})
	})

	t.Run("reject", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			h := f.heldHandover(t, lifecycle.HandoverContent{})
			v := heldVersion(f.tenant, 1)
			reason, at := reasonRejected, time.Date(2027, 3, 2, 0, 0, 0, 0, time.UTC)
			v.DeletedAt, v.DeletedReason, v.PurgeDueAt = &at, &reason, &at
			steps := append(base(f, h),
				func(err error) { f.versions.EXPECT().RetentionDays(gomock.Any(), f.tenant).Return(30, err) },
				lock(f, h),
				func(err error) { f.store.EXPECT().Reject(gomock.Any(), f.tenant, h.ID, gomock.Any()).Return(h, err) },
				func(err error) {
					f.versions.EXPECT().SoftDeleteHandover(gomock.Any(), f.tenant, h.ID, gomock.Any(), gomock.Any()).
						Return([]uuid.UUID{v.ID}, err)
				},
				func(err error) {
					f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{v}, err)
				},
				func(err error) { f.appendErr = err })
			return steps, decide(t, f, h, HandoverDecision{Decision: DecisionReject})
		})
	})
}

func TestReopenAndExpiryPassOnEveryFailure(t *testing.T) {
	expired := lifecycle.RejectedExpired

	t.Run("reopen", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			h := f.heldHandover(t, lifecycle.HandoverContent{})
			h.State, h.RejectionReason = lifecycle.HandoverRejected, &expired
			key := f.keyed(t)
			steps := []func(error){
				func(err error) { f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, err) },
				func(err error) { f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, err) },
				func(err error) { f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, err) },
				func(err error) { f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, err) },
				func(err error) { f.store.EXPECT().Reopen(gomock.Any(), f.tenant, h.ID, 14).Return(0, err) },
				func(err error) { f.appendErr = err },
			}
			return steps, func() error {
				_, _, err := f.svc.Reopen(context.Background(), f.person(), key, h.ID)
				return err
			}
		})
	})

	t.Run("expiry", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			ctrl := gomock.NewController(t)
			claims := lifecyclemocks.NewMockHandoverClaimer(ctrl)
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), f.tenant, gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			f.svc.WithExpiry(claims, tx)
			h := lifecycle.Handover{ID: uuid.New(), TenantID: f.tenant}
			steps := []func(error){
				func(err error) {
					claims.EXPECT().ClaimExpired(gomock.Any(), expiryBatch).Return([]lifecycle.Handover{h}, err)
				},
				func(err error) { f.store.EXPECT().Expire(gomock.Any(), f.tenant, h.ID).Return(h, err) },
				func(err error) { f.versions.EXPECT().RetentionDays(gomock.Any(), f.tenant).Return(30, err) },
				func(err error) {
					f.versions.EXPECT().SoftDeleteHandover(gomock.Any(), f.tenant, h.ID, gomock.Any(), gomock.Any()).Return(nil, err)
				},
				func(err error) { f.appendErr = err },
			}
			return steps, func() error {
				_, err := f.svc.ExpireDue(context.Background())
				return err
			}
		})
	})
}

var _ = idempotency.Result{}
