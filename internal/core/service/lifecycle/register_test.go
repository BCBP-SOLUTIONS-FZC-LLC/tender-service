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

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// regRig wires the register read to a snapshot that marks the context its reads run in.
type regRig struct {
	svc   *Register
	store *lifecyclemocks.MockKeyDestructionRegister
}

type regSnapshotKey struct{}

func newRegRig(t *testing.T) *regRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &regRig{store: lifecyclemocks.NewMockKeyDestructionRegister(ctrl)}
	tx := mocks.NewMockSnapshotRunner(ctrl)
	tx.EXPECT().RunSnapshot(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error {
		return fn(context.WithValue(ctx, regSnapshotKey{}, true))
	}).AnyTimes()
	r.svc = NewRegister(tx, r.store)
	return r
}

var regAsOf = time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)

func regRows(n int) []portlc.RegisterRow {
	rows := make([]portlc.RegisterRow, n)
	for i := range rows {
		rows[i] = portlc.RegisterRow{
			ID: uuid.MustParse("01900000-0000-7000-8000-00000000000" + string(rune('1'+i))), TenantID: uuid.New(), Purpose: "records",
			ApprovedAt: regAsOf.Add(-time.Hour),
		}
	}
	return rows
}

func TestRegisterPageReadsOneSnapshotAndNamesTheNextRow(t *testing.T) {
	r := newRegRig(t)
	changedAfter := regAsOf.Add(-24 * time.Hour)
	after := uuid.New()
	rows := regRows(3)
	r.store.EXPECT().SnapshotTime(gomock.Any()).DoAndReturn(func(ctx context.Context) (time.Time, error) {
		assert.Equal(t, true, ctx.Value(regSnapshotKey{}), "as_of is read in the page's transaction (§5.2.1.12.8)")
		return regAsOf, nil
	})
	r.store.EXPECT().RegisterPage(gomock.Any(), changedAfter, &after, 3).DoAndReturn(
		func(ctx context.Context, _ time.Time, _ *uuid.UUID, _ int) ([]portlc.RegisterRow, error) {
			assert.Equal(t, true, ctx.Value(regSnapshotKey{}), "the rows are read in the same snapshot")
			return rows, nil
		})

	page, err := r.svc.Page(context.Background(), changedAfter, &after, 2)
	require.NoError(t, err)
	assert.True(t, page.AsOf.Equal(regAsOf))
	assert.Equal(t, rows[:2], page.Rows, "a page holds at most the limit")
	require.NotNil(t, page.Next)
	assert.Equal(t, rows[1].ID, *page.Next, "the cursor names the last row of the page")
}

func TestRegisterLastPageHasNoNext(t *testing.T) {
	r := newRegRig(t)
	r.store.EXPECT().SnapshotTime(gomock.Any()).Return(regAsOf, nil)
	r.store.EXPECT().RegisterPage(gomock.Any(), gomock.Any(), (*uuid.UUID)(nil), 501).Return(regRows(1), nil)

	page, err := r.svc.Page(context.Background(), regAsOf.Add(-time.Hour), nil, 500)
	require.NoError(t, err)
	assert.Len(t, page.Rows, 1)
	assert.Nil(t, page.Next)
}

func TestRegisterPassesAReadFailureThrough(t *testing.T) {
	down := errors.New("db down")
	t.Run("snapshot time", func(t *testing.T) {
		r := newRegRig(t)
		r.store.EXPECT().SnapshotTime(gomock.Any()).Return(time.Time{}, down)
		_, err := r.svc.Page(context.Background(), regAsOf, nil, 10)
		assert.ErrorIs(t, err, down)
	})
	t.Run("rows", func(t *testing.T) {
		r := newRegRig(t)
		r.store.EXPECT().SnapshotTime(gomock.Any()).Return(regAsOf, nil)
		r.store.EXPECT().RegisterPage(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
		_, err := r.svc.Page(context.Background(), regAsOf, nil, 10)
		assert.ErrorIs(t, err, down)
	})
}
