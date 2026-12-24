package consumer

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

func authoringOver(ctrl *gomock.Controller) (*svcauth.Authoring, *authoringmocks.MockStore) {
	store := authoringmocks.NewMockStore(ctrl)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, nil).AnyTimes()
	return svcauth.New(svcauth.Deps{Store: store, Tenders: tenders}), store
}

func TestForceRoutedAlignmentRefusesWhatItCannotRead(t *testing.T) {
	// The service has no store: a refused event reaches no peer and no table.
	align := AuthoringWorkflowHandlers(svcauth.New(svcauth.Deps{}))["WorkflowInstanceForceRouted"][0]
	tenant, tender := uuid.New(), uuid.New()
	ctx := context.Background()

	_, err := align.Prepare(ctx, testEvent("WorkflowInstanceForceRouted", tenant, `{`))
	assert.ErrorIs(t, err, ErrPoison)
	live, err := align.Prepare(ctx, testEvent("WorkflowInstanceForceRouted", tenant, `{"direction":"forward"}`))
	require.NoError(t, err)
	assert.Nil(t, live, "a forward move reads no live instance")

	_, err = align.Apply(ctx, testEvent("WorkflowInstanceForceRouted", tenant, `{`), []string{"Eng/Prep"})
	assert.ErrorIs(t, err, ErrPoison)
	keys, err := align.Apply(ctx, testEvent("WorkflowInstanceForceRouted", tenant, `{"direction":"back"}`), nil)
	require.NoError(t, err)
	assert.Empty(t, keys, "nothing was prepared, so nothing is aligned")
	keys, err = align.Apply(ctx, testEvent("WorkflowInstanceForceRouted", tenant, `{"direction":"back","business_key":"a-company","subject_id":"`+tender.String()+`"}`), []string{"Eng/Prep"})
	require.NoError(t, err)
	assert.Empty(t, keys, "an instance of another kind of subject aligns nothing")
	nobody := testEvent("WorkflowInstanceForceRouted", uuid.Nil, `{"direction":"back"}`)
	live, err = align.Prepare(ctx, nobody)
	require.NoError(t, err)
	assert.Nil(t, live, "an event about no tenant reads no live instance")
	keys, err = align.Apply(ctx, nobody, live)
	require.NoError(t, err)
	assert.Empty(t, keys, "and aligns nothing")
}

func TestForceRoutedAlignmentReturnsTheStoreFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc, store := authoringOver(ctrl)
	align := AuthoringWorkflowHandlers(svc)["WorkflowInstanceForceRouted"][0]
	tenant, tender, stage, actor := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	down := errors.New("database down")
	store.EXPECT().LockOpenDeliverablesOfStage(gomock.Any(), tenant, stage).Return(nil, down)

	_, err := align.Apply(context.Background(), testEvent("WorkflowInstanceForceRouted", tenant,
		`{"direction":"back","business_key":"`+stage.String()+`","subject_id":"`+tender.String()+`","actor_user_id":"`+actor.String()+`"}`), []string{"Eng/Prep"})
	assert.ErrorIs(t, err, down, "the inbox transaction rolls back and the message is redelivered")
}

func TestForceRoutedAlignmentWithNothingOpenChangesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc, store := authoringOver(ctrl)
	align := AuthoringWorkflowHandlers(svc)["WorkflowInstanceForceRouted"][0]
	tenant, tender, stage := uuid.New(), uuid.New(), uuid.New()
	store.EXPECT().LockOpenDeliverablesOfStage(gomock.Any(), tenant, stage).Return([]authoring.Deliverable{}, nil)
	store.EXPECT().ApprovedDeliverablesOfStage(gomock.Any(), tenant, stage).Return([]authoring.Deliverable{}, nil)

	keys, err := align.Apply(context.Background(), testEvent("WorkflowInstanceForceRouted", tenant,
		`{"direction":"back","business_key":"`+stage.String()+`","subject_id":"`+tender.String()+`"}`), []string{"Eng/Prep"})
	require.NoError(t, err, "a Stage with no Deliverable aligns without an actor")
	assert.Empty(t, keys)
}

func TestSupersededTaskRefusesWhatItCannotRead(t *testing.T) {
	handlers := AuthoringWorkflowHandlers(svcauth.New(svcauth.Deps{}))
	tenant := uuid.New()
	for _, eventType := range []string{"WorkflowTaskReassigned", "WorkflowTaskSuperseded"} {
		drop := handlers[eventType][0]
		_, err := drop.Apply(context.Background(), testEvent(eventType, tenant, `{`), nil)
		assert.ErrorIs(t, err, ErrPoison, eventType)
		_, err = drop.Apply(context.Background(), testEvent(eventType, uuid.Nil, `{}`), nil)
		assert.ErrorIs(t, err, ErrPoison, "%s for no tenant", eventType)
		keys, err := drop.Apply(context.Background(), testEvent(eventType, tenant, `{"business_key":"a-company"}`), nil)
		require.NoError(t, err, eventType)
		assert.Empty(t, keys, "%s on another kind of subject drops nothing", eventType)
	}
}

func TestGenerationHandlersCoverEverySubscribedType(t *testing.T) {
	handlers := AuthoringGenerationHandlers(svcauth.New(svcauth.Deps{}))
	assert.Len(t, handlers, 9)
	for _, eventType := range []string{svcauth.GenerationProgressed, svcauth.OutlineReady, svcauth.SectionCompleted,
		svcauth.GenerationCompleted, svcauth.GenerationFailed, svcauth.GenerationCancelled} {
		require.Len(t, handlers[eventType], 1, eventType)
	}
}

func TestGenerationTypesTheModuleSkipsAreAcknowledgedNotUnknown(t *testing.T) {
	handlers := AuthoringGenerationHandlers(svcauth.New(svcauth.Deps{}))
	for _, eventType := range []string{"GenerationStarted", "GenerationGapReported", "ArtefactRegenerated"} {
		require.Len(t, handlers[eventType], 1, eventType)
		keys, err := handlers[eventType][0].Apply(context.Background(), testEvent(eventType, uuid.New(), `{}`), nil)
		require.NoError(t, err, eventType)
		assert.Empty(t, keys, eventType)
	}
}

func TestGenerationEventsRefuseWhatNamesNoRun(t *testing.T) {
	h := AuthoringGenerationHandlers(svcauth.New(svcauth.Deps{}))[svcauth.GenerationProgressed][0]
	tenant := uuid.New()
	ctx := context.Background()
	for name, ev := range map[string]Event{
		"payload that does not decode": testEvent(svcauth.GenerationProgressed, tenant, `{`),
		"no generation id and subject": testEvent(svcauth.GenerationProgressed, tenant, `{}`),
		"no tenant":                    testEvent(svcauth.GenerationProgressed, uuid.Nil, `{"generation_id":"g-1"}`),
	} {
		_, err := h.Prepare(ctx, ev)
		assert.ErrorIs(t, err, ErrPoison, "prepare: %s", name)
		_, err = h.Apply(ctx, ev, nil)
		assert.ErrorIs(t, err, ErrPoison, "apply: %s", name)
	}
}

func TestGenerationEventFindsTheRunByTheEnvelopeSubject(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc, store := authoringOver(ctrl)
	h := AuthoringGenerationHandlers(svc)[svcauth.GenerationProgressed][0]
	tenant, tender := uuid.New(), uuid.New()
	ctx := context.Background()

	ev := testEvent(svcauth.GenerationProgressed, tenant, `{}`)
	ev.Subject = "gen-from-subject"
	store.EXPECT().RunByGeneration(gomock.Any(), tenant, "gen-from-subject").Return(authoring.Run{}, authoring.ErrNotFound)
	p, err := h.Prepare(ctx, ev)
	require.NoError(t, err)
	assert.Nil(t, p, "an event for a run this service does not hold is skipped")
	keys, err := h.Apply(ctx, ev, p)
	require.NoError(t, err)
	assert.Empty(t, keys)

	store.EXPECT().RunByGeneration(gomock.Any(), tenant, "gen-2").Return(authoring.Run{}, authoring.ErrNotFound)
	store.EXPECT().StartingRunOfTender(gomock.Any(), tenant, tender).Return(true, nil)
	_, err = h.Prepare(ctx, testEvent(svcauth.GenerationProgressed, tenant, `{"generation_id":"gen-2","tender_id":"`+tender.String()+`"}`))
	assert.ErrorIs(t, err, svcauth.ErrRunStarting, "a run whose start answer has not arrived asks for redelivery")

	down := errors.New("database down")
	store.EXPECT().RunByGeneration(gomock.Any(), tenant, "gen-3").Return(authoring.Run{}, down)
	_, err = h.Prepare(ctx, testEvent(svcauth.GenerationProgressed, tenant, `{"generation_id":"gen-3"}`))
	assert.ErrorIs(t, err, down)
}

func TestMembershipRevokedDeletesThePreferencesAndRecipient(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc, store := authoringOver(ctrl)
	h := AuthoringMembershipHandlers(svc)["MembershipRevoked"][0]
	tenant, user := uuid.New(), uuid.New()
	ctx := context.Background()

	_, err := h.Apply(ctx, testEvent("MembershipRevoked", tenant, `{`), nil)
	assert.ErrorIs(t, err, ErrPoison)
	_, err = h.Apply(ctx, testEvent("MembershipRevoked", tenant, `{}`), nil)
	assert.ErrorIs(t, err, ErrPoison, "no user")
	_, err = h.Apply(ctx, testEvent("MembershipRevoked", uuid.Nil, `{"user_id":"`+user.String()+`"}`), nil)
	assert.ErrorIs(t, err, ErrPoison, "no tenant")

	data := `{"user_id":"` + user.String() + `"}`
	store.EXPECT().DeletePreferencesOfUser(gomock.Any(), tenant, user).Return(nil)
	store.EXPECT().RemoveRunRecipient(gomock.Any(), tenant, user).Return(nil)
	store.EXPECT().OpenTendersOwnedIn(gomock.Any(), tenant, user).Return(nil, nil)
	keys, err := h.Apply(ctx, testEvent("MembershipRevoked", tenant, data), nil)
	require.NoError(t, err)
	assert.Empty(t, keys)

	down := errors.New("database down")
	store.EXPECT().DeletePreferencesOfUser(gomock.Any(), tenant, user).Return(down)
	_, err = h.Apply(ctx, testEvent("MembershipRevoked", tenant, data), nil)
	assert.ErrorIs(t, err, down, "the recipient is not removed when the preferences could not be")

	store.EXPECT().DeletePreferencesOfUser(gomock.Any(), tenant, user).Return(nil)
	store.EXPECT().RemoveRunRecipient(gomock.Any(), tenant, user).Return(down)
	_, err = h.Apply(ctx, testEvent("MembershipRevoked", tenant, data), nil)
	assert.ErrorIs(t, err, down, "the owner is not cleared when the recipient could not be removed")
}

func TestMergeKeepsModuleOrder(t *testing.T) {
	named := func(key string) Handler {
		return Invalidate(func(Event) []string { return []string{key} })
	}
	out := Merge(map[string][]Handler{"T": {named("first")}}, map[string][]Handler{"T": {named("second")}, "U": {named("other")}})
	var ran []string
	for _, h := range out["T"] {
		keys, err := h.Apply(context.Background(), Event{}, nil)
		require.NoError(t, err)
		ran = append(ran, keys...)
	}
	assert.Equal(t, []string{"first", "second"}, ran, "both modules' handlers run, in the order given")
	assert.Len(t, out["U"], 1)
}
