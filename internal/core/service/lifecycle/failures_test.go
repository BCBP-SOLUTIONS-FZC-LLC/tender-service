package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestFailureGaugesSetFromOneQuery(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockFailureGaugeStore(ctrl), lifecyclemocks.NewMockFailureGaugeMetrics(ctrl)
	stats := []portlc.FailureStat{{Operation: "stage_start", Open: 2, OldestAge: time.Hour}}
	store.EXPECT().OpenFailureStats(gomock.Any()).Return(stats, nil)
	gauge.EXPECT().OpenFailures(stats)
	require.NoError(t, NewFailureGauges(store, gauge).Refresh(context.Background()))
}

func TestFailureListStopsAfterThreeRoundsAndNamesTheLastRowExamined(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, grants := lifecyclemocks.NewMockFailureStore(ctrl), mocks.NewMockGrants(ctrl)
	svc := NewFailures(NewAccess(nil, grants, nil), store, nil, nil, nil)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	var lastExamined lifecycle.Failure
	store.EXPECT().Failures(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, lifecycle.FailureFilter) ([]lifecycle.Failure, error) {
			a, b := uuid.New(), uuid.New()
			lastExamined = lifecycle.Failure{ID: uuid.New(), TenderID: &b, CreatedAt: time.Now()}
			return []lifecycle.Failure{{ID: uuid.New(), TenderID: &a, CreatedAt: time.Now()}, lastExamined}, nil
		}).Times(3)
	store.EXPECT().RestrictedTenders(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) { return ids, nil }).Times(3)
	grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Len(2)).Return([]access.Grant{{}, {}}, nil).Times(3)

	page, err := svc.List(context.Background(), id, lifecycle.FailureFilter{Limit: 1})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "every failure of the three rounds is hidden")
	require.NotNil(t, page.Next, "a short page still names where to read on")
	assert.Equal(t, lastExamined.ID, page.Next.ID, "the cursor holds the last row examined")
}

func TestFailureList_MoreThan50RestrictedTenders_ChecksGrantsInChunksOfFiftyAndMatchesEachToItsTender(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockFailureStore(ctrl)
	var (
		mu     sync.Mutex
		sizes  []int
		viewed = map[uuid.UUID]bool{}
	)
	rows := make([]lifecycle.Failure, 120)
	for i := range rows {
		tender := uuid.New()
		rows[i] = lifecycle.Failure{ID: uuid.New(), TenderID: &tender, CreatedAt: time.Now()}
	}
	// Indexes on each side of a chunk edge, so a result matched to the wrong chunk shows.
	for _, i := range []int{0, 49, 50, 99, 100, 119} {
		viewed[*rows[i].TenderID] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Items []struct {
				TenderID uuid.UUID `json:"tender_id"`
			} `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		results := make([]map[string]any, len(req.Items))
		mu.Lock()
		sizes = append(sizes, len(req.Items))
		for i, it := range req.Items {
			results[i] = map[string]any{"has_access": viewed[it.TenderID], "access_level": "view"}
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	acl := tenderacl.New(peer.New("tender_acl", srv.URL, nil), time.Second, time.Second, time.Second)

	svc := NewFailures(NewAccess(nil, acl, nil), store, nil, nil, nil)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	store.EXPECT().Failures(gomock.Any(), id.TenantID, gomock.Any()).Return(rows, nil)
	store.EXPECT().RestrictedTenders(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) { return ids, nil })

	page, err := svc.List(context.Background(), id, lifecycle.FailureFilter{Limit: 120})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []int{50, 50, 20}, sizes, "120 restricted Tenders go out as three calls of at most 50 pairs")
	var got []uuid.UUID
	for _, f := range page.Items {
		got = append(got, f.ID)
	}
	var want []uuid.UUID
	for _, i := range []int{0, 49, 50, 99, 100, 119} {
		want = append(want, rows[i].ID)
	}
	assert.Equal(t, want, got, "only the Tenders the caller holds a view grant for stay, each matched by its place in the chunk")
}

func TestFailureDismiss_RestrictedTender_NeedsOnlyAViewGrant(t *testing.T) {
	cases := []struct {
		name    string
		level   access.Level
		visible bool
	}{
		{name: "a view grant dismisses the failure", level: access.LevelView, visible: true},
		{name: "no grant hides the failure", level: access.LevelNone, visible: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, tenders := lifecyclemocks.NewMockFailureStore(ctrl), lifecyclemocks.NewMockStore(ctrl)
			grants, keys, log := mocks.NewMockGrants(ctrl), mocks.NewMockIdempotencyStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			id := admin()
			tender := uuid.New()
			failure := lifecycle.Failure{ID: uuid.New(), TenantID: id.TenantID, TenderID: &tender, Operation: "stage_start"}
			store.EXPECT().Failure(gomock.Any(), id.TenantID, failure.ID).Return(failure, nil).AnyTimes()
			store.EXPECT().RestrictedTenders(gomock.Any(), id.TenantID, []uuid.UUID{tender}).Return([]uuid.UUID{tender}, nil).AnyTimes()
			grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, []port.GrantPair{{TenderID: tender, UserID: id.UserID}}).
				Return([]access.Grant{{Level: tc.level}}, nil).AnyTimes()
			if tc.visible {
				keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
				keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
				tenders.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{}, nil)
				store.EXPECT().LockFailure(gomock.Any(), id.TenantID, failure.ID).Return(failure, nil)
				store.EXPECT().ResolveFailure(gomock.Any(), id.TenantID, failure.ID, id.UserID, lifecycle.ResolutionDismissed).Return(failure, nil)
				log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
			}
			svc := NewFailures(NewAccess(nil, grants, tenders), store, write.NewRunner(tx, keys), log, nil)

			_, _, err := svc.Dismiss(context.Background(), id, &write.Key{Value: "k", Fingerprint: "fp"}, failure.ID, nil)
			if tc.visible {
				require.NoError(t, err)
				return
			}
			assert.Equal(t, errcode.TerminalFailureNotFound, codeOf(t, err))
		})
	}
}

func TestFailureReadWhosePeerMessageCannotBeDecryptedAnswersEncryptionUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, crypto := lifecyclemocks.NewMockFailureStore(ctrl), mocks.NewMockEncrypter(ctrl)
	id := admin()
	protected := "vault:v1:x"
	failure := lifecycle.Failure{ID: uuid.New(), TenantID: id.TenantID, Operation: "stage_start", Protected: &protected}
	store.EXPECT().Failure(gomock.Any(), id.TenantID, failure.ID).Return(failure, nil)
	store.EXPECT().RestrictedTenders(gomock.Any(), id.TenantID, gomock.Len(0)).Return(nil, nil)
	crypto.EXPECT().Decrypt(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
	svc := NewFailures(NewAccess(nil, nil, nil), store, nil, nil, crypto)

	got, err := svc.Get(context.Background(), id, failure.ID)

	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
	assert.Equal(t, FailureDetail{}, got, "no part of the record is answered")
}

func TestFailureGaugesKeepTheirValueWhenTheReadFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockFailureGaugeStore(ctrl), lifecyclemocks.NewMockFailureGaugeMetrics(ctrl)
	store.EXPECT().OpenFailureStats(gomock.Any()).Return(nil, errors.New("db down"))
	err := NewFailureGauges(store, gauge).Refresh(context.Background())
	assert.ErrorContains(t, err, "open failure stats")
}
