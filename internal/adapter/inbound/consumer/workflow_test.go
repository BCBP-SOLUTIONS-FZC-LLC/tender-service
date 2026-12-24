package consumer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	domlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

type unmatchedMetrics struct {
	port.NopMetrics
	types []string
}

func (m *unmatchedMetrics) InboundUnmatched(eventType string) { m.types = append(m.types, eventType) }

func applyOf(t *testing.T, h Handler, ev Event) ([]string, error) {
	t.Helper()
	require.NotNil(t, h.Apply)
	return h.Apply(context.Background(), ev, nil)
}

func TestWorkflowHandlersRefuseWhatTheyCannotRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	metrics := &unmatchedMetrics{}
	// The engine store has no expectation: a refused or unmatched event reads nothing.
	handlers := WorkflowHandlers(svclc.NewWorkflowEvents(lifecyclemocks.NewMockEngineStore(ctrl), nil, nil, metrics, nopLogger{}))
	tenant := uuid.New()
	instanceType := svclc.InstanceTypes()[0]

	_, err := applyOf(t, handlers[instanceType][0], testEvent(instanceType, tenant, `{`))
	assert.ErrorIs(t, err, ErrPoison, "an instance event whose payload does not decode is poison")
	_, err = applyOf(t, handlers[instanceType][0], testEvent(instanceType, uuid.Nil, `{}`))
	assert.ErrorIs(t, err, ErrPoison, "an instance event for no tenant is poison")

	keys, err := applyOf(t, handlers[instanceType][0], testEvent(instanceType, tenant, `{"business_key":"a-company","subject_id":"x"}`))
	require.NoError(t, err)
	assert.Empty(t, keys)
	assert.Equal(t, []string{instanceType}, metrics.types, "an instance of another kind of subject is counted as unmatched and left alone")

	_, err = applyOf(t, handlers["WorkflowTaskCreated"][0], testEvent("WorkflowTaskCreated", tenant, `{`))
	assert.ErrorIs(t, err, ErrPoison, "a task event whose payload does not decode is poison")
}

func TestTaskEventsDropTheDashboardOfEveryNamedUser(t *testing.T) {
	handlers := WorkflowHandlers(svclc.NewWorkflowEvents(nil, nil, nil, port.NopMetrics{}, nopLogger{}))
	tenant, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	keys, err := applyOf(t, handlers["WorkflowTaskReassigned"][0], testEvent("WorkflowTaskReassigned", tenant,
		`{"assignee_user_ids":["`+a.String()+`"],"old_user_id":"`+b.String()+`","new_user_id":"`+c.String()+`"}`))
	require.NoError(t, err)
	assert.Equal(t, []string{svclc.DashboardKey(tenant, a), svclc.DashboardKey(tenant, b), svclc.DashboardKey(tenant, c)}, keys)

	keys, err = applyOf(t, handlers["WorkflowTaskReassigned"][0], testEvent("WorkflowTaskReassigned", tenant, `{}`))
	require.NoError(t, err)
	assert.Empty(t, keys, "an event that names no user drops nothing")
}

func TestMembershipHandlerRefusesAnEventWithoutAUserOrTenant(t *testing.T) {
	h := MembershipHandlers()["MembershipRevoked"][0]
	user := uuid.New()
	_, err := applyOf(t, h, testEvent("MembershipRevoked", uuid.New(), `{}`))
	assert.ErrorIs(t, err, ErrPoison, "no user")
	_, err = applyOf(t, h, testEvent("MembershipRevoked", uuid.Nil, `{"user_id":"`+user.String()+`"}`))
	assert.ErrorIs(t, err, ErrPoison, "no tenant")
	_, err = applyOf(t, h, testEvent("MembershipRevoked", uuid.New(), `{`))
	assert.ErrorIs(t, err, ErrPoison, "no payload")
}

// grantChecks builds the after-commit checks over mocks whose transaction runs its function in place.
func grantChecks(ctrl *gomock.Controller) (*svclc.GrantChecks, *lifecyclemocks.MockStore, *lifecyclemocks.MockWorkflowEngine) {
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store, engine := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
	return svclc.NewGrantChecks(tx, store, mocks.NewMockGrants(ctrl), engine, mocks.NewMockOutbox(ctrl)), store, engine
}

func TestGrantCheckOfAReassignedTask(t *testing.T) {
	ctrl := gomock.NewController(t)
	g, store, _ := grantChecks(ctrl)
	workflow, _ := GrantCheckHandlers(g)
	after := workflow["WorkflowTaskReassigned"][0].After
	require.NotNil(t, after)
	tenant, tender, stage, user := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ctx := context.Background()

	// No expectation on the store for the three refusals: nothing is read for them.
	assert.ErrorIs(t, after(ctx, testEvent("WorkflowTaskReassigned", tenant, `{`), nil), ErrPoison)
	assert.NoError(t, after(ctx, testEvent("WorkflowTaskReassigned", tenant, `{"business_key":"`+stage.String()+`","subject_id":"`+tender.String()+`"}`), nil),
		"a reassignment naming no new assignee checks nothing")
	assert.NoError(t, after(ctx, testEvent("WorkflowTaskReassigned", uuid.Nil, `{"new_user_id":"`+user.String()+`"}`), nil),
		"an event for no tenant checks nothing")
	assert.NoError(t, after(ctx, testEvent("WorkflowTaskReassigned", tenant, `{"new_user_id":"`+user.String()+`","business_key":"a-company"}`), nil),
		"a task of another kind of subject checks nothing")

	data := `{"business_key":"` + stage.String() + `","subject_id":"` + tender.String() + `","new_user_id":"` + user.String() + `","task_id":"` + uuid.NewString() + `"}`
	store.EXPECT().Get(gomock.Any(), tenant, tender).Return(domlc.Tender{ID: tender, Restricted: false}, nil)
	assert.NoError(t, after(ctx, testEvent("WorkflowTaskReassigned", tenant, data), nil), "an open Tender needs no grant check")

	down := errors.New("database down")
	store.EXPECT().Get(gomock.Any(), tenant, tender).Return(domlc.Tender{}, down)
	assert.ErrorIs(t, after(ctx, testEvent("WorkflowTaskReassigned", tenant, data), nil), down, "a failed read is returned to the dispatcher, which logs it")
}

func TestGrantCheckOfARevokedMember(t *testing.T) {
	ctrl := gomock.NewController(t)
	g, _, engine := grantChecks(ctrl)
	_, membership := GrantCheckHandlers(g)
	after := membership["MembershipRevoked"][0].After
	require.NotNil(t, after)
	tenant, user := uuid.New(), uuid.New()
	ctx := context.Background()

	assert.ErrorIs(t, after(ctx, testEvent("MembershipRevoked", tenant, `{`), nil), ErrPoison)
	assert.NoError(t, after(ctx, testEvent("MembershipRevoked", tenant, `{}`), nil), "no user named, nothing to check")
	assert.NoError(t, after(ctx, testEvent("MembershipRevoked", uuid.Nil, `{"user_id":"`+user.String()+`"}`), nil), "no tenant, nothing to check")

	engine.EXPECT().RevokedUserSteps(gomock.Any(), tenant, user).Return(nil, nil)
	assert.NoError(t, after(ctx, testEvent("MembershipRevoked", tenant, `{"user_id":"`+user.String()+`"}`), nil), "a member with no open task publishes nothing")

	down := errors.New("engine down")
	engine.EXPECT().RevokedUserSteps(gomock.Any(), tenant, user).Return(nil, down)
	assert.ErrorIs(t, after(ctx, testEvent("MembershipRevoked", tenant, `{"user_id":"`+user.String()+`"}`), nil), down)
}

func connectorHandler(t *testing.T, tenant uuid.UUID, idem *mocks.MockIdempotencyStore, crypto *mocks.MockEncrypter, profiles *mocks.MockProfileSource) Handler {
	t.Helper()
	prof, err := profile.Parse([]byte(`{"intake_flow":{"submission_nodes":{"SendMail":"clarification"}}}`))
	require.NoError(t, err)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	return ConnectorHandlers(svcseal.NewConnectorIntake(svcseal.ConnectorIntakeDeps{Idem: idem, Profiles: profiles, Crypto: crypto}))["WorkflowTaskCompleted"][0]
}

func TestConnectorHandlerRecordsAMappedSendStep(t *testing.T) {
	ctrl := gomock.NewController(t)
	idem, crypto, profiles := mocks.NewMockIdempotencyStore(ctrl), mocks.NewMockEncrypter(ctrl), mocks.NewMockProfileSource(ctrl)
	tenant, tender, stage, task := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	h := connectorHandler(t, tenant, idem, crypto, profiles)
	data := `{"business_key":"` + stage.String() + `","subject_id":"` + tender.String() + `","task_id":"` + task.String() +
		`","node_key":"SendMail","connector_type":"send-email","mapped_outputs":{"recipients":["a@x.example"],"attachments":[]},"completed_by_user_id":"` + uuid.NewString() + `"}`
	ev := testEvent("WorkflowTaskCompleted", tenant, data)
	ev.Time = time.Now()

	crypto.EXPECT().Encrypt(gomock.Any(), tenant, "idempotency_key", task, gomock.Any()).Return("c", nil)
	prepared, err := h.Prepare(context.Background(), ev)
	require.NoError(t, err)
	require.NotNil(t, prepared)

	idem.EXPECT().Claim(gomock.Any(), tenant, task.String(), gomock.Any(), gomock.Any()).Return(nil, nil)
	idem.EXPECT().SetPending(gomock.Any(), tenant, task.String(), svcseal.ResultConnectorSubmission, tender).Return(nil)
	idem.EXPECT().SetPendingRequest(gomock.Any(), tenant, task.String(), "c").Return(nil)
	keys, err := h.Apply(context.Background(), ev, prepared)
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestConnectorHandlerLeavesOtherCompletionsAlone(t *testing.T) {
	ctrl := gomock.NewController(t)
	idem, crypto, profiles := mocks.NewMockIdempotencyStore(ctrl), mocks.NewMockEncrypter(ctrl), mocks.NewMockProfileSource(ctrl)
	tenant, tender, stage, task := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	h := connectorHandler(t, tenant, idem, crypto, profiles)
	ids := `"business_key":"` + stage.String() + `","subject_id":"` + tender.String() + `","task_id":"` + task.String() + `"`

	_, err := h.Prepare(context.Background(), testEvent("WorkflowTaskCompleted", tenant, `{`))
	assert.ErrorIs(t, err, ErrPoison)
	_, err = h.Prepare(context.Background(), testEvent("WorkflowTaskCompleted", uuid.Nil, `{}`))
	assert.ErrorIs(t, err, ErrPoison)
	for name, data := range map[string]string{
		"a person's task":         `{` + ids + `,"node_key":"SendMail"}`,
		"another kind of subject": `{"business_key":"a-company","subject_id":"x","task_id":"` + task.String() + `","connector_type":"send-email","node_key":"SendMail"}`,
		"no task id":              `{"business_key":"` + stage.String() + `","subject_id":"` + tender.String() + `","connector_type":"send-email","node_key":"SendMail"}`,
		"an unmapped node":        `{` + ids + `,"connector_type":"send-email","node_key":"Other"}`,
	} {
		prepared, err := h.Prepare(context.Background(), testEvent("WorkflowTaskCompleted", tenant, data))
		require.NoError(t, err, name)
		assert.Nil(t, prepared, name)
		keys, err := h.Apply(context.Background(), testEvent("WorkflowTaskCompleted", tenant, data), prepared)
		require.NoError(t, err, name)
		assert.Empty(t, keys, name)
	}

	down := errors.New("profile service down")
	profiles2 := mocks.NewMockProfileSource(ctrl)
	profiles2.EXPECT().Latest(gomock.Any(), gomock.Any()).Return(profile.Profile{}, down)
	h2 := ConnectorHandlers(svcseal.NewConnectorIntake(svcseal.ConnectorIntakeDeps{Profiles: profiles2}))["WorkflowTaskCompleted"][0]
	_, err = h2.Prepare(context.Background(), testEvent("WorkflowTaskCompleted", tenant, `{`+ids+`,"connector_type":"send-email","node_key":"SendMail"}`))
	assert.ErrorIs(t, err, down)
}
