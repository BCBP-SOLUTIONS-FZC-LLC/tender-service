package write

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func runner(t *testing.T) (*Runner, *mocks.MockIdempotencyStore) {
	t.Helper()
	r, keys, _ := runnerTx(t)
	return r, keys
}

// runnerTx also counts the serializable transactions.
func runnerTx(t *testing.T) (*Runner, *mocks.MockIdempotencyStore, *int) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	serializable := new(int)
	tx.EXPECT().RunSerializable(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { *serializable++; return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	return NewRunner(tx, keys), keys, serializable
}

func TestReplay(t *testing.T) {
	tenant := uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	done := idempotency.Result{Status: 200, Type: "deliverable", ID: uuid.New()}
	ctx := context.Background()
	cases := []struct {
		name     string
		rec      *idempotency.Record
		replayed bool
		code     *errcode.Code
	}{
		{"missing key", nil, false, nil},
		{"completed key replays", &idempotency.Record{Fingerprint: "fp", Result: &done}, true, nil},
		{"unfinished key runs the request", &idempotency.Record{Fingerprint: "fp"}, false, nil},
		{"another body is refused", &idempotency.Record{Fingerprint: "other", Result: &done}, false, &errcode.IdempotencyKeyReused},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, keys := runner(t)
			keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(c.rec, nil)
			res, replayed, err := r.Replay(ctx, tenant, key)
			assert.Equal(t, c.replayed, replayed)
			if c.code != nil {
				e, ok := errcode.As(err)
				require.True(t, ok)
				assert.Equal(t, *c.code, e.Code)
				return
			}
			require.NoError(t, err)
			if replayed {
				assert.Equal(t, done, res)
			}
		})
	}
	res, replayed, err := (&Runner{}).Replay(ctx, tenant, nil)
	require.NoError(t, err)
	assert.False(t, replayed, "a request with no key never replays")
	assert.Zero(t, res)
}

func TestLocal(t *testing.T) {
	tenant := uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	created := idempotency.Result{Status: 201, Type: "tender", ID: uuid.New()}
	ctx := context.Background()

	t.Run("new key runs the effect and completes the key", func(t *testing.T) {
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, nil)
		keys.EXPECT().Complete(gomock.Any(), tenant, "k", created).Return(nil)
		res, replayed, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return created, nil })
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, created, res)
	})

	t.Run("completed key replays without running the effect", func(t *testing.T) {
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp", Result: &created}, nil)
		res, replayed, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) {
			t.Fatal("the effect must not run on a replay")
			return idempotency.Result{}, nil
		})
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, created, res)
	})

	tests := []struct {
		name string
		rec  idempotency.Record
		want errcode.Code
	}{
		{name: "another body reuses the key", rec: idempotency.Record{Fingerprint: "other", Result: &created}, want: errcode.IdempotencyKeyReused},
		{name: "an in-flight lease", rec: idempotency.Record{Fingerprint: "fp", LeaseUntil: ptr(time.Now().Add(time.Minute))}, want: errcode.IdempotencyKeyInFlight},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, keys := runner(t)
			keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&tt.rec, nil)
			_, _, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return created, nil })
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}

	t.Run("no key runs the effect only", func(t *testing.T) {
		r, _ := runner(t)
		_, replayed, err := r.Local(ctx, tenant, nil, func(context.Context) (idempotency.Result, error) { return created, nil })
		require.NoError(t, err)
		assert.False(t, replayed)
	})

	t.Run("a failed effect completes no key", func(t *testing.T) {
		r, keys := runner(t)
		boom := errors.New("boom")
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, nil)
		_, _, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return idempotency.Result{}, boom })
		assert.ErrorIs(t, err, boom)
	})

	t.Run("a failed claim stops the write", func(t *testing.T) {
		r, keys := runner(t)
		boom := errors.New("claim")
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, boom)
		_, _, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return created, nil })
		assert.ErrorIs(t, err, boom)
	})
}

func ptr[T any](v T) *T { return &v }

func TestRefused(t *testing.T) {
	refusal := errcode.New(errcode.IssueNotProposed, "")
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"a coded refusal":                {refusal, true},
		"a reference refusal":            {errcode.New(errcode.SubmissionReferenceInvalid, ""), true},
		"a wrapped refusal":              {fmt.Errorf("apply: %w", refusal), true},
		"a code of 500 and above":        {errcode.New(errcode.EncryptionUnavailable, ""), false},
		"an unclear commit":              {errors.New("commit: connection reset"), false},
		"a joined error":                 {errors.Join(refusal, errors.New("rollback failed")), false},
		"a joined error under a wrapper": {fmt.Errorf("tx: %w", errors.Join(refusal, errors.New("x"))), false},
		"no error":                       {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, Refused(c.err))
		})
	}
}

func TestLapsedActsOn(t *testing.T) {
	t.Parallel()
	tenant, acted := uuid.New(), uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	claimed := func(fingerprint string, lease *time.Time, kind string, id uuid.UUID, result *idempotency.Result) *idempotency.Record {
		return &idempotency.Record{Fingerprint: fingerprint, LeaseUntil: lease, ActsOnType: kind, ActsOnID: id, Result: result}
	}
	cases := []struct {
		name string
		rec  *idempotency.Record
		want bool
	}{
		{"a lapsed claim of the kind names its row", claimed("fp", &past, "step", acted, nil), true},
		{"a missing key names nothing", nil, false},
		{"a claim inside its lease names nothing", claimed("fp", &future, "step", acted, nil), false},
		{"a claim of another body names nothing", claimed("other", &past, "step", acted, nil), false},
		{"a claim of another kind names nothing", claimed("fp", &past, "grant", acted, nil), false},
		{"a claim that named no row names nothing", claimed("fp", &past, "step", uuid.Nil, nil), false},
		{"a completed key names nothing", claimed("fp", &past, "step", acted, &idempotency.Result{Status: 200}), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, keys := runner(t)
			keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(c.rec, nil)

			got, ok, err := r.LapsedActsOn(context.Background(), tenant, key, "step")

			require.NoError(t, err)
			assert.Equal(t, c.want, ok)
			if c.want {
				assert.Equal(t, acted, got)
			}
		})
	}
	_, ok, err := (&Runner{}).LapsedActsOn(context.Background(), tenant, nil, "step")
	require.NoError(t, err)
	assert.False(t, ok, "a request with no key has no claim")
}

func TestRemote(t *testing.T) {
	tenant := uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	done := idempotency.Result{Status: 201, Type: "access_grant", ID: uuid.New()}
	ctx := context.Background()
	var steps []string
	op := Remote{
		Lease:   30 * time.Second,
		Claimed: func(context.Context) error { steps = append(steps, "claimed"); return nil },
		Call: func(_ context.Context, repeat bool) error {
			steps = append(steps, "call"+map[bool]string{true: " again"}[repeat])
			return nil
		},
		Effect: func(context.Context) (idempotency.Result, error) {
			steps = append(steps, "effect")
			return done, nil
		},
	}

	t.Run("new key claims with a lease, calls, then completes", func(t *testing.T) {
		steps = nil
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Not(gomock.Nil())).Return(nil, nil)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
		keys.EXPECT().Complete(gomock.Any(), tenant, "k", done).Return(nil)
		res, replayed, err := r.Remote(ctx, tenant, key, op)
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, done, res)
		assert.Equal(t, []string{"claimed", "call", "effect"}, steps)
	})

	t.Run("a lapsed lease is taken over and the call repeats without the claim step", func(t *testing.T) {
		steps = nil
		r, keys := runner(t)
		past := time.Now().Add(-time.Minute)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp", LeaseUntil: &past}, nil)
		keys.EXPECT().TakeOver(gomock.Any(), tenant, "k", gomock.Any()).Return(nil)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
		keys.EXPECT().Complete(gomock.Any(), tenant, "k", done).Return(nil)
		_, _, err := r.Remote(ctx, tenant, key, op)
		require.NoError(t, err)
		assert.Equal(t, []string{"call again", "effect"}, steps)
	})

	t.Run("a live lease answers in flight, a completed key replays", func(t *testing.T) {
		steps = nil
		r, keys := runner(t)
		future := time.Now().Add(time.Minute)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp", LeaseUntil: &future}, nil)
		_, _, err := r.Remote(ctx, tenant, key, op)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.IdempotencyKeyInFlight, e.Code)

		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp", Result: &done}, nil)
		res, replayed, err := r.Remote(ctx, tenant, key, op)
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, done, res)
		assert.Empty(t, steps)
	})

	t.Run("a row completed meanwhile by a takeover is replayed, not written twice", func(t *testing.T) {
		steps = nil
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp", Result: &done}, nil)
		res, replayed, err := r.Remote(ctx, tenant, key, op)
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, done, res)
		assert.Equal(t, []string{"claimed", "call"}, steps, "the effect does not run again")
	})

	t.Run("a failed call leaves the row to its lease", func(t *testing.T) {
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
		failing := op
		failing.Call = func(context.Context, bool) error { return errors.New("peer down") }
		_, _, err := r.Remote(ctx, tenant, key, failing)
		require.Error(t, err)
	})
}

type outcomes struct {
	port.NopMetrics
	seen []string
}

func (o *outcomes) IdempotencyOutcome(r string) { o.seen = append(o.seen, r) }

func TestIdempotencyOutcomes(t *testing.T) {
	tenant, ctx := uuid.New(), context.Background()
	key := &Key{Value: "k", Fingerprint: "fp"}
	done := idempotency.Result{Status: 200, ID: uuid.New()}
	effect := func(context.Context) (idempotency.Result, error) { return done, nil }
	r, keys := runner(t)
	m := &outcomes{}
	r.WithMetrics(m)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, nil)
	keys.EXPECT().Complete(gomock.Any(), tenant, "k", done).Return(nil)
	_, _, _ = r.Local(ctx, tenant, key, effect)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp", Result: &done}, nil)
	_, _, _ = r.Local(ctx, tenant, key, effect)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "other", Result: &done}, nil)
	_, _, _ = r.Local(ctx, tenant, key, effect)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp", LeaseUntil: ptr(time.Now().Add(time.Minute))}, nil)
	_, _, _ = r.Local(ctx, tenant, key, effect)
	_, _, _ = r.Local(ctx, tenant, nil, effect)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, errors.New("down"))
	_, _, _ = r.Local(ctx, tenant, key, effect)
	assert.Equal(t, []string{"new", "replay", "reused", "in_flight"}, m.seen, "no key and a failed write count nothing")
}

func TestReplayCountsOnlyTheAnswersItGives(t *testing.T) {
	tenant, ctx := uuid.New(), context.Background()
	key := &Key{Value: "k", Fingerprint: "fp"}
	done := idempotency.Result{Status: 200, ID: uuid.New()}
	r, keys := runner(t)
	m := &outcomes{}
	r.WithMetrics(m)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "other", Result: &done}, nil)
	_, _, _ = r.Replay(ctx, tenant, key)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	_, _, _ = r.Replay(ctx, tenant, key)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(nil, nil)
	_, _, _ = r.Replay(ctx, tenant, key)
	_, _, _ = r.Replay(ctx, tenant, nil)
	assert.Equal(t, []string{"reused"}, m.seen, "a refused reuse is counted; an unfinished, a missing and no key are not")
}

func TestRemoteNamesThePendingRowOfANewKey(t *testing.T) {
	tenant, row := uuid.New(), uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	var steps []string
	op := Remote{
		Lease:   time.Minute,
		Pending: &Pending{Type: "quarantine_retry", ID: row},
		Claimed: func(context.Context) error { steps = append(steps, "claimed"); return nil },
		Call:    func(context.Context, bool) error { steps = append(steps, "call"); return nil },
		Effect:  func(context.Context) (idempotency.Result, error) { return idempotency.Result{Status: 200}, nil },
	}
	r, keys := runner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().SetPending(gomock.Any(), tenant, "k", "quarantine_retry", row).DoAndReturn(
		func(context.Context, uuid.UUID, string, string, uuid.UUID) error {
			steps = append(steps, "pending")
			return nil
		})
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	keys.EXPECT().Complete(gomock.Any(), tenant, "k", gomock.Any()).Return(nil)
	_, _, err := r.Remote(context.Background(), tenant, key, op)
	require.NoError(t, err)
	assert.Equal(t, []string{"pending", "claimed", "call"}, steps, "the row is named in the claim transaction, so a sweep can find the request")

	r, keys = runner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().SetPending(gomock.Any(), tenant, "k", "quarantine_retry", row).Return(errors.New("boom"))
	_, _, err = r.Remote(context.Background(), tenant, key, op)
	assert.Error(t, err, "a row that cannot be named fails the claim")
}

func TestRemoteStoresThePendingRequest(t *testing.T) {
	tenant, row := uuid.New(), uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	op := Remote{
		Lease:   time.Minute,
		Pending: &Pending{Type: "access_grant", ID: row, Protected: "vault:v1:x"},
		Call:    func(context.Context, bool) error { return nil },
		Effect:  func(context.Context) (idempotency.Result, error) { return idempotency.Result{Status: 201}, nil },
	}
	r, keys := runner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().SetPending(gomock.Any(), tenant, "k", "access_grant", row).Return(nil)
	keys.EXPECT().SetPendingRequest(gomock.Any(), tenant, "k", "vault:v1:x").Return(nil)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	keys.EXPECT().Complete(gomock.Any(), tenant, "k", gomock.Any()).Return(nil)
	_, _, err := r.Remote(context.Background(), tenant, key, op)
	require.NoError(t, err)

	r, keys = runner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().SetPending(gomock.Any(), tenant, "k", "access_grant", row).Return(nil)
	keys.EXPECT().SetPendingRequest(gomock.Any(), tenant, "k", "vault:v1:x").Return(errors.New("boom"))
	_, _, err = r.Remote(context.Background(), tenant, key, op)
	assert.Error(t, err, "a request that cannot be stored fails the claim")
}

func repairRunner(t *testing.T) (*Runner, *mocks.MockIdempotencyStore) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	return NewRunner(tx, keys), keys
}

func TestPendingReadsTheStaleRow(t *testing.T) {
	tenant := uuid.New()
	r, keys := repairRunner(t)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "fp", Pending: "vault:v1:x"}, nil)
	rec, err := r.Pending(context.Background(), tenant, "k")
	require.NoError(t, err)
	assert.Equal(t, "vault:v1:x", rec.Pending)
}

func TestRepair(t *testing.T) {
	tenant := uuid.New()
	ctx := context.Background()
	done := idempotency.Result{Status: 201, Type: "access_grant"}
	effect := func(res *idempotency.Result, err error) func(context.Context) (*idempotency.Result, error) {
		return func(context.Context) (*idempotency.Result, error) { return res, err }
	}

	r, keys := repairRunner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	keys.EXPECT().Complete(gomock.Any(), tenant, "k", done).Return(nil)
	ok, err := r.Repair(ctx, tenant, "k", "fp", effect(&done, nil))
	require.NoError(t, err)
	assert.True(t, ok, "the effect runs and the row completes")

	r, keys = repairRunner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	keys.EXPECT().Release(gomock.Any(), tenant, "k").Return(nil)
	ok, err = r.Repair(ctx, tenant, "k", "fp", effect(nil, nil))
	require.NoError(t, err)
	assert.True(t, ok, "an effect with no result releases the row")

	r, keys = repairRunner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp", Result: &done}, nil)
	ok, err = r.Repair(ctx, tenant, "k", "fp", effect(&done, errors.New("not called")))
	require.NoError(t, err)
	assert.False(t, ok, "a completed row ends the case (§8.6 rule 3)")

	r, keys = repairRunner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, nil)
	ok, err = r.Repair(ctx, tenant, "k", "fp", effect(&done, nil))
	require.NoError(t, err)
	assert.False(t, ok, "a deleted row is not recreated")

	r, keys = repairRunner(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	_, err = r.Repair(ctx, tenant, "k", "fp", effect(nil, errors.New("boom")))
	assert.Error(t, err)
}

func TestRelease(t *testing.T) {
	tenant := uuid.New()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	keys := mocks.NewMockIdempotencyStore(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
	keys.EXPECT().Release(gomock.Any(), tenant, "k").Return(nil)
	require.NoError(t, NewRunner(tx, keys).Release(context.Background(), tenant, "k"), "a repair deletes a row of a tenant it does not run in")
}

func TestRemoteSerializableAndRelease(t *testing.T) {
	tenant := uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	ctx := context.Background()
	limit := errcode.New(errcode.TenderLimitReached, "")
	op := Remote{
		Lease: time.Minute, Serializable: true,
		Call:   func(context.Context, bool) error { return nil },
		Effect: func(context.Context) (idempotency.Result, error) { return idempotency.Result{}, limit },
		Release: func(err error) bool {
			e, ok := errcode.As(err)
			return ok && e.Code == errcode.TenderLimitReached
		},
	}

	r, keys, serializable := runnerTx(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	keys.EXPECT().Release(gomock.Any(), tenant, "k").Return(nil)
	_, _, err := r.Remote(ctx, tenant, key, op)
	assert.Equal(t, limit, err, "the effect's refusal answers")
	assert.Equal(t, 1, *serializable, "the effect ran serializable (§7.4.4 step 2)")

	op.Effect = func(context.Context) (idempotency.Result, error) { return idempotency.Result{}, errors.New("boom") }
	r, keys, _ = runnerTx(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	_, _, err = r.Remote(ctx, tenant, key, op)
	assert.Error(t, err, "another failure keeps the lease")
}

func TestRemoteReleasesTheKeyOfACallerThatHasGone(t *testing.T) {
	tenant := uuid.New()
	limit := errcode.New(errcode.TenderLimitReached, "")
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	r, keys, _ := runnerTx(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
	keys.EXPECT().Release(gomock.Any(), tenant, "k").DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, _ string) error { return ctx.Err() })

	_, _, err := r.Remote(ctx, tenant, &Key{Value: "k", Fingerprint: "fp"}, Remote{
		Lease: time.Minute,
		Call:  func(context.Context, bool) error { return nil },
		Effect: func(context.Context) (idempotency.Result, error) {
			leave()
			return idempotency.Result{}, limit
		},
		Release: func(error) bool { return true },
	})

	assert.Equal(t, limit, err, "the key is deleted although the request has ended, so a repeat runs at once")
}

func TestRemoteReleaseCall(t *testing.T) {
	tenant := uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	missing := errcode.New(errcode.GrantNotFound, "")
	op := Remote{
		Lease:       time.Minute,
		Call:        func(context.Context, bool) error { return missing },
		ReleaseCall: Refused,
	}

	r, keys, _ := runnerTx(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(nil, nil)
	keys.EXPECT().Release(gomock.Any(), tenant, "k").Return(nil)
	_, _, err := r.Remote(context.Background(), tenant, key, op)
	assert.Equal(t, missing, err)

	stale := time.Now().Add(-time.Minute)
	r, keys, _ = runnerTx(t)
	keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", gomock.Any()).Return(&idempotency.Record{Fingerprint: "fp", LeaseUntil: &stale}, nil)
	keys.EXPECT().TakeOver(gomock.Any(), tenant, "k", gomock.Any()).Return(nil)
	_, _, err = r.Remote(context.Background(), tenant, key, op)
	assert.Equal(t, missing, err, "a refused repeat keeps the key, whose first call may have taken effect")
}

func TestFinish(t *testing.T) {
	tenant := uuid.New()
	key := Key{Value: "k", Fingerprint: "fp"}
	stored := idempotency.Result{Status: 200, Type: "deliverable", ID: uuid.New()}
	earlier := idempotency.Result{Status: 200, Type: "review_outcome:completed", ID: uuid.New()}
	cases := []struct {
		name     string
		rec      *idempotency.Record
		wantDone *idempotency.Result
		complete bool
	}{
		{"a lapsed row takes the result", &idempotency.Record{Fingerprint: "fp"}, nil, true},
		{"a missing row is created with the result", nil, nil, true},
		{"a row another writer completed is handed to the effect and keeps its result", &idempotency.Record{Fingerprint: "fp", Result: &earlier}, &earlier, false},
		{"a key of another body is left alone", &idempotency.Record{Fingerprint: "other", Result: &earlier}, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, keys := repairRunner(t)
			keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(c.rec, nil)
			if c.complete {
				keys.EXPECT().Complete(gomock.Any(), tenant, "k", stored).Return(nil)
			}
			ran := false

			err := r.Finish(context.Background(), tenant, key, func(_ context.Context, done *idempotency.Result) (idempotency.Result, error) {
				ran = true
				assert.Equal(t, c.wantDone, done)
				return stored, nil
			})

			require.NoError(t, err)
			assert.True(t, ran)
		})
	}

	t.Run("a failed effect completes nothing", func(t *testing.T) {
		r, keys := repairRunner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp"}, nil)
		boom := errors.New("boom")

		err := r.Finish(context.Background(), tenant, key, func(context.Context, *idempotency.Result) (idempotency.Result, error) {
			return idempotency.Result{}, boom
		})

		assert.ErrorIs(t, err, boom)
	})

	t.Run("a failed claim runs no effect", func(t *testing.T) {
		r, keys := repairRunner(t)
		boom := errors.New("boom")
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, boom)

		err := r.Finish(context.Background(), tenant, key, func(context.Context, *idempotency.Result) (idempotency.Result, error) {
			t.Fatal("the effect ran")
			return idempotency.Result{}, nil
		})

		assert.ErrorIs(t, err, boom)
	})
}
