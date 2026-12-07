package authoring

import (
	"context"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
)

const authoringDraftKey = "draft-key"

// authoringDraftEnv wires RequestGeneration over strict fakes: a call a case does not expect fails the test.
type authoringDraftEnv struct {
	svc            *Authoring
	reads          *authoringmocks.MockReadStore
	gen            *authoringmocks.MockGeneration
	tenders        *lifecyclemocks.MockTenderAccess
	ents           *mocks.MockEntitlementSource
	counter        *mocks.MockCounter
	tenant, tender uuid.UUID
	tenderRow      lifecycle.Tender
	section        authoring.Section
	deliverable    authoring.Deliverable
	caller         identity.Identity
	counted        []string
	// over names the counter scope ("user" or "tenant") whose count exceeds its limit.
	over string
}

func newAuthoringDraftEnv(t *testing.T) *authoringDraftEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &authoringDraftEnv{
		reads:   authoringmocks.NewMockReadStore(ctrl),
		gen:     authoringmocks.NewMockGeneration(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		ents:    mocks.NewMockEntitlementSource(ctrl),
		counter: mocks.NewMockCounter(ctrl),
		tenant:  uuid.New(),
		tender:  uuid.New(),
	}
	entry := "scope"
	e.tenderRow = lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New(), OwningDepartmentID: uuid.New(),
		Eligibility: authoring.Generatable, ProfileVersion: "pv-1",
	}
	e.section = authoring.Section{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, DeliverableID: e.deliverable.ID, EntryKey: &entry, State: authoring.SectionNotStarted,
	}
	e.caller = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-draft"}
	e.svc = New(Deps{
		Reads: e.reads, Tenders: e.tenders, Entitlements: e.ents, Generation: e.gen,
		Limiter: ratelimit.New(e.counter), GenerationLimit: ratelimit.Limit{PerUser: 2, PerTenant: 5},
	})
	return e
}

func (e *authoringDraftEnv) request(in GenerationRequest) (io.ReadCloser, error) {
	return e.svc.RequestGeneration(context.Background(), e.caller, authoringDraftKey, e.tender, e.section.ID, in)
}

func (e *authoringDraftEnv) loadsTender(times int) {
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(e.tenderRow, nil).Times(times)
}

func (e *authoringDraftEnv) readsSection(times int) {
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(e.section, nil).Times(times)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.section.DeliverableID).Return(e.deliverable, nil).Times(times)
}

func (e *authoringDraftEnv) tenantActive(times int) {
	e.ents.EXPECT().Get(gomock.Any(), e.tenant).Return(port.Entitlements{State: "active"}, nil).Times(times)
}

// countsWindows answers each window count; the scope in over answers a count above its limit.
func (e *authoringDraftEnv) countsWindows(times int) {
	e.counter.EXPECT().Incr(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, key string, _ time.Duration) (int64, error) {
			e.counted = append(e.counted, key)
			if e.over == "tenant" && strings.Contains(key, ":generation:tenant:") {
				return 6, nil
			}
			if e.over == "user" && strings.Contains(key, ":generation:"+e.caller.UserID.String()+":") {
				return 3, nil
			}
			return 1, nil
		}).Times(times)
}

// noOpenSteps leaves the Deliverable's stage without an instance, so no step is read.
func (e *authoringDraftEnv) noOpenSteps(times int) {
	e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, nil).Times(times)
}

func (e *authoringDraftEnv) peerStreams(times int, call *portauth.DraftCall) {
	e.gen.EXPECT().Draft(gomock.Any(), e.tenant, portauth.CallerOf(e.caller), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ portauth.Caller, c portauth.DraftCall) (io.ReadCloser, error) {
			*call = c
			return io.NopCloser(strings.NewReader("event: draft\ndata: {}\n\n")), nil
		}).Times(times)
}

func TestRequestGeneration_PeerCall_CarriesSectionTypeRegimeAndStructureOnlyWhenSet(t *testing.T) {
	t.Parallel()
	typ, regime, structure := authoring.SectionCompliance, "eu_directive", "two_envelope"
	cases := []struct {
		name                                string
		typ                                 *authoring.SectionType
		regime, structure                   *string
		wantType, wantRegime, wantStructure string
	}{
		{name: "each is sent when set", typ: &typ, regime: &regime, structure: &structure,
			wantType: "compliance", wantRegime: "eu_directive", wantStructure: "two_envelope"},
		{name: "each is empty when unset"},
		{name: "only the Tender's regime is set", regime: &regime, wantRegime: "eu_directive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDraftEnv(t)
			e.section.Type = tc.typ
			e.tenderRow.Regime, e.tenderRow.Structure = tc.regime, tc.structure
			e.loadsTender(1)
			e.readsSection(1)
			e.tenantActive(1)
			e.countsWindows(2)
			e.noOpenSteps(1)
			var call portauth.DraftCall
			e.peerStreams(1, &call)

			body, err := e.request(GenerationRequest{Prompt: "p"})

			require.NoError(t, err)
			require.NoError(t, body.Close())
			assert.Equal(t, portauth.DraftCall{
				TenderID: e.tender, SectionRef: "scope", SectionType: tc.wantType, ProfileVersion: "pv-1", Prompt: "p",
				Regime: tc.wantRegime, Structure: tc.wantStructure, Key: authoringDraftKey,
				Recipients: []authoring.Recipient{{Kind: "department", ID: e.deliverable.OwningDepartmentID}},
			}, call)
		})
	}
}

func TestRequestGeneration_CitationWriteFails_CountsAndLogsTheFailureWithTheTraceID(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	e := newAuthoringDraftEnv(t)
	store, metrics, logger := authoringmocks.NewMockStore(ctrl), mocks.NewMockMetrics(ctrl), mocks.NewMockLogger(ctrl)
	e.svc = New(Deps{
		Reads: e.reads, Tenders: e.tenders, Entitlements: e.ents, Generation: e.gen, Store: store, Metrics: metrics, Log: logger,
		Limiter: ratelimit.New(e.counter), GenerationLimit: ratelimit.Limit{PerUser: 2, PerTenant: 5},
	})
	e.loadsTender(1)
	e.readsSection(1)
	e.tenantActive(1)
	e.countsWindows(2)
	e.noOpenSteps(1)
	e.gen.EXPECT().Draft(gomock.Any(), e.tenant, portauth.CallerOf(e.caller), gomock.Any()).Return(io.NopCloser(strings.NewReader(
		"event: verdict\ndata: {\"generation_id\":\"gen-1\",\"artefact_id\":\"art-1\",\"version_no\":2}\n\n")), nil)
	store.EXPECT().UpsertCitation(gomock.Any(), gomock.Any()).Return(errors.New("database down"))
	metrics.EXPECT().CitationStoreFailure().Times(1)
	var fields map[string]any
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, f map[string]any) { fields = f })

	body, err := e.request(GenerationRequest{Prompt: "p"})
	require.NoError(t, err)
	_, err = io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())

	assert.Equal(t, "req-draft", fields["trace_id"])
	assert.Equal(t, "gen-1", fields["generation_id"])
	assert.Equal(t, "database down", fields["error"])
}

func TestRecipientsOf_UnparseableIDs_AreDropped(t *testing.T) {
	t.Parallel()
	user, dept := uuid.New(), uuid.New()
	in := []map[string]any{
		{"kind": "department", "id": dept.String()},
		{"kind": "user", "id": "not-a-uuid"},
		{"kind": "user"},
		{"kind": "user", "id": user.String()},
	}

	got := recipientsOf(in)

	assert.Equal(t, []authoring.Recipient{{Kind: "department", ID: dept}, {Kind: "user", ID: user}}, got)
	assert.Equal(t, []authoring.Recipient{}, recipientsOf(nil), "no recipients are an empty list, never nil")
}

func TestRequestGeneration_OverTheLimit_AnswersRateLimitedWithTheSecondsToTheNextMinuteAndOpensNoStream(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		over      string
		wantCount int
	}{
		{"the caller's count is above the limit, so the tenant's is not counted", "user", 1},
		{"the tenant's count is above the limit", "tenant", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDraftEnv(t)
			e.over = tc.over
			e.loadsTender(1)
			e.readsSection(1)
			e.tenantActive(1)
			e.countsWindows(tc.wantCount)

			body, err := e.request(GenerationRequest{Prompt: "p"})

			assert.Nil(t, body)
			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.RateLimited, got.Code)
			assert.Positive(t, got.RetryAfter)
			assert.LessOrEqual(t, got.RetryAfter, time.Minute)
			assert.Len(t, e.counted, tc.wantCount)
		})
	}
}

func TestRequestGeneration_SameKeyTwice_OpensASecondStreamAndCountsEachCall(t *testing.T) {
	t.Parallel()
	e := newAuthoringDraftEnv(t)
	e.loadsTender(2)
	e.readsSection(2)
	e.tenantActive(2)
	e.countsWindows(4)
	e.noOpenSteps(2)
	var call portauth.DraftCall
	e.peerStreams(2, &call)

	for range 2 {
		body, err := e.request(GenerationRequest{Prompt: "p"})
		require.NoError(t, err)
		require.NoError(t, body.Close())
		assert.Equal(t, authoringDraftKey, call.Key, "the key is forwarded to the peer, which deduplicates")
	}

	assert.Len(t, e.counted, 4, "each call is counted by the limiter; the route keeps no replay of its own")
}
