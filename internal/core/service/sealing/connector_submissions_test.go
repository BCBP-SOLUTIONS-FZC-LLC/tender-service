package sealing_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

const goodOutputs = `{"recipients":["a@x.example"],"attachments":[]}`

type intakeRig struct {
	svc      *svcseal.ConnectorIntake
	idem     *mocks.MockIdempotencyStore
	crypto   *mocks.MockEncrypter
	failures *lifecyclemocks.MockFailureRecorder
	profiles *mocks.MockProfileSource
	step     svcseal.ConnectorStep
}

func newIntakeRig(t *testing.T, nodes string) *intakeRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &intakeRig{
		idem: mocks.NewMockIdempotencyStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl), failures: lifecyclemocks.NewMockFailureRecorder(ctrl),
		profiles: mocks.NewMockProfileSource(ctrl),
		step: svcseal.ConnectorStep{TenantID: uuid.New(), TenderID: uuid.New(), StageID: uuid.New(), TaskID: uuid.New(), NodeKey: "SendMail",
			ConnectorType: "send-email", Outputs: json.RawMessage(goodOutputs), At: time.Now()},
	}
	prof, err := profile.Parse([]byte(`{"intake_flow":{"submission_nodes":` + nodes + `}}`))
	require.NoError(t, err)
	r.profiles.EXPECT().Latest(gomock.Any(), r.step.TenantID).Return(prof, nil).AnyTimes()
	r.svc = svcseal.NewConnectorIntake(svcseal.ConnectorIntakeDeps{Idem: r.idem, Profiles: r.profiles, Crypto: r.crypto, Failures: r.failures})
	return r
}

func TestConnectorIntake_UnmappedNode_IsIgnored(t *testing.T) {
	r := newIntakeRig(t, `{"Other":"clarification"}`)
	p, err := r.svc.Prepare(context.Background(), r.step)
	require.NoError(t, err)
	assert.Nil(t, p)
	require.NoError(t, r.svc.Apply(context.Background(), r.step, p), "an ignored event reads and writes nothing")
}

func TestConnectorIntake_ProfileUnreadable_FailsBeforeTheTransaction(t *testing.T) {
	ctrl := gomock.NewController(t)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), gomock.Any()).Return(profile.Profile{}, errors.New("profile service down"))
	svc := svcseal.NewConnectorIntake(svcseal.ConnectorIntakeDeps{Profiles: profiles})
	_, err := svc.Prepare(context.Background(), svcseal.ConnectorStep{TenantID: uuid.New()})
	assert.Error(t, err)
}

func TestConnectorIntake_MappedStep_StoresTheEncryptedFieldsUnderTheTaskId(t *testing.T) {
	r := newIntakeRig(t, `{"SendMail":"clarification"}`)
	var plain []byte
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.step.TenantID, "idempotency_key", r.step.TaskID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, p []byte) (string, error) {
			plain = p
			return "ciphertext", nil
		})
	p, err := r.svc.Prepare(context.Background(), r.step)
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Contains(t, string(plain), "a@x.example")
	assert.Contains(t, string(plain), `"kind":"clarification"`)

	key := r.step.TaskID.String()
	r.idem.EXPECT().Claim(gomock.Any(), r.step.TenantID, key, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _, _ string, lease *time.Time) (*idempotency.Record, error) {
			require.NotNil(t, lease)
			assert.Zero(t, lease.Unix(), "the row is due at once")
			return nil, nil
		})
	r.idem.EXPECT().SetPending(gomock.Any(), r.step.TenantID, key, svcseal.ResultConnectorSubmission, r.step.TenderID).Return(nil)
	r.idem.EXPECT().SetPendingRequest(gomock.Any(), r.step.TenantID, key, "ciphertext").Return(nil)
	require.NoError(t, r.svc.Apply(context.Background(), r.step, p))
}

func TestConnectorIntake_EncryptionFails_FailsBeforeTheTransaction(t *testing.T) {
	r := newIntakeRig(t, `{"SendMail":"clarification"}`)
	r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", errors.New("key service down"))
	_, err := r.svc.Prepare(context.Background(), r.step)
	assert.Error(t, err)
}

func TestConnectorIntake_RepeatedTask_ChangesNothing(t *testing.T) {
	r := newIntakeRig(t, `{"SendMail":"clarification"}`)
	r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("c", nil)
	p, err := r.svc.Prepare(context.Background(), r.step)
	require.NoError(t, err)
	r.idem.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&idempotency.Record{}, nil)
	require.NoError(t, r.svc.Apply(context.Background(), r.step, p))
}

func TestConnectorIntake_StepThatCannotMakeARecord_WritesTheTerminalFailureOnce(t *testing.T) {
	const clarification, mainOffer = `{"SendMail":"clarification"}`, `{"SendMail":"main_offer"}`
	for name, c := range map[string]struct {
		nodes  string
		mutate func(*svcseal.ConnectorStep)
	}{
		"no outputs":                    {clarification, func(s *svcseal.ConnectorStep) { s.Outputs = nil }},
		"a connector with no channel":   {clarification, func(s *svcseal.ConnectorStep) { s.ConnectorType = "http-call" }},
		"a kind the record cannot hold": {mainOffer, func(*svcseal.ConnectorStep) {}},
	} {
		r := newIntakeRig(t, c.nodes)
		step := r.step
		c.mutate(&step)
		p, err := r.svc.Prepare(context.Background(), step)
		require.NoError(t, err, name)
		require.NotNil(t, p, name)

		key := step.TaskID.String()
		r.idem.EXPECT().Claim(gomock.Any(), step.TenantID, key, gomock.Any(), gomock.Any()).Return(nil, nil)
		r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
			assert.Equal(t, svcseal.OpConnectorSubmission, f.Operation, name)
			assert.Equal(t, step.TenderID, *f.TenderID, name)
			assert.Equal(t, step.TaskID, *f.SubjectID, name)
			assert.Equal(t, 1, f.Attempts, name)
			assert.NotEmpty(t, f.ErrorCode, name)
			return nil
		})
		r.idem.EXPECT().Complete(gomock.Any(), step.TenantID, key, idempotency.Result{Status: 422, Type: svcseal.ResultConnectorSubmission}).Return(nil)
		require.NoError(t, r.svc.Apply(context.Background(), step, p), name)
	}
}

func TestConnectorIntake_FailureRecordFails_FailsTheTransaction(t *testing.T) {
	r := newIntakeRig(t, `{"SendMail":"clarification"}`)
	r.step.Outputs = nil
	p, err := r.svc.Prepare(context.Background(), r.step)
	require.NoError(t, err)
	r.idem.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
	r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(errors.New("write failed"))
	assert.Error(t, r.svc.Apply(context.Background(), r.step, p))
}

type recordsRig struct {
	svc        *svcseal.ConnectorRecords
	claims     *mocks.MockConnectorClaimer
	idem       *mocks.MockIdempotencyStore
	crypto     *mocks.MockEncrypter
	principals *authoringmocks.MockPrincipals
	failures   *lifecyclemocks.MockFailureRecorder
	row        port.ConnectorRow
}

func newRecordsRig(t *testing.T, attempts int) *recordsRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &recordsRig{
		claims: mocks.NewMockConnectorClaimer(ctrl), idem: mocks.NewMockIdempotencyStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl),
		principals: authoringmocks.NewMockPrincipals(ctrl), failures: lifecyclemocks.NewMockFailureRecorder(ctrl),
		row: port.ConnectorRow{TenantID: uuid.New(), Key: uuid.NewString(), Attempts: attempts},
	}
	r.svc = svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{Tx: tx, Claims: r.claims, Idem: r.idem, Crypto: r.crypto, Principals: r.principals,
		Failures: r.failures, Submissions: svcseal.NewSubmissions(svcseal.SubmissionDeps{})})
	r.claims.EXPECT().ClaimConnector(gomock.Any(), time.Minute, 10).Return([]port.ConnectorRow{r.row}, nil)
	return r
}

func TestConnectorRecords_ClaimFails_ReturnsTheError(t *testing.T) {
	ctrl := gomock.NewController(t)
	claims := mocks.NewMockConnectorClaimer(ctrl)
	claims.EXPECT().ClaimConnector(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	_, err := svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{Claims: claims}).Pass(context.Background(), 1, time.Minute)
	assert.Error(t, err)
}

func TestConnectorRecords_RowGoneOrCompleted_WritesNothing(t *testing.T) {
	for name, rec := range map[string]*idempotency.Record{"gone": nil, "completed": {Result: &idempotency.Result{Status: 201}}} {
		r := newRecordsRig(t, 1)
		r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(rec, nil)
		n, err := r.svc.Pass(context.Background(), 10, time.Minute)
		require.NoError(t, err, name)
		assert.Zero(t, n, name)
	}
}

func TestConnectorRecords_FailureBeforeTheLastAttempt_LeavesTheRowForTheNextRun(t *testing.T) {
	r := newRecordsRig(t, 23)
	tender := uuid.New()
	r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(&idempotency.Record{Pending: "c", ActsOnType: svcseal.ResultConnectorSubmission, ActsOnID: tender}, nil)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.row.TenantID, gomock.Any()).Return(nil, errors.New("key service down"))
	n, err := r.svc.Pass(context.Background(), 10, time.Minute)
	assert.Error(t, err)
	assert.Zero(t, n)
}

func TestConnectorRecords_FailureAtTheLastAttempt_WritesTheTerminalFailureAndCompletesTheRow(t *testing.T) {
	for name, cause := range map[string]error{"plain": errors.New("key service down"), "coded": errcode.New(errcode.ObjectStoreUnavailable, "")} {
		r := newRecordsRig(t, 24)
		tender := uuid.New()
		rec := &idempotency.Record{Pending: "c", ActsOnType: svcseal.ResultConnectorSubmission, ActsOnID: tender}
		r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(rec, nil).Times(2)
		r.crypto.EXPECT().Decrypt(gomock.Any(), r.row.TenantID, gomock.Any()).Return(nil, cause)
		r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
			assert.Equal(t, svcseal.OpConnectorSubmission, f.Operation, name)
			assert.Equal(t, 24, f.Attempts, name)
			assert.Equal(t, tender, *f.TenderID, name)
			assert.Equal(t, r.row.Key, f.SubjectID.String(), name)
			if _, coded := errcode.As(cause); coded {
				assert.Equal(t, errcode.ObjectStoreUnavailable.Name(), f.ErrorCode, name)
			} else {
				assert.Equal(t, "CONNECTOR_RECORD_FAILED", f.ErrorCode, name)
			}
			return nil
		})
		r.idem.EXPECT().Complete(gomock.Any(), r.row.TenantID, r.row.Key, idempotency.Result{Status: 500, Type: svcseal.ResultConnectorSubmission}).Return(nil)
		_, err := r.svc.Pass(context.Background(), 10, time.Minute)
		assert.Error(t, err, name, "the failure is still reported to the job")
	}
}

func TestConnectorRecords_LastAttemptFindsTheRowCompleted_WritesNoFailure(t *testing.T) {
	r := newRecordsRig(t, 24)
	first := &idempotency.Record{Pending: "c"}
	r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(first, nil)
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("down"))
	r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(&idempotency.Record{Result: &idempotency.Result{Status: 201}}, nil)
	_, err := r.svc.Pass(context.Background(), 10, time.Minute)
	assert.Error(t, err)
}

func TestConnectorRecords_KeyThatIsNoTaskId_FailsItsAttemptAndTheNextRowGoesOn(t *testing.T) {
	ctrl := gomock.NewController(t)
	claims := mocks.NewMockConnectorClaimer(ctrl)
	claims.EXPECT().ClaimConnector(gomock.Any(), gomock.Any(), gomock.Any()).Return([]port.ConnectorRow{
		{TenantID: uuid.New(), Key: "not-a-task-id", Attempts: 24}, {TenantID: uuid.New(), Key: "x", Attempts: 1}}, nil)
	n, err := svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{Claims: claims}).Pass(context.Background(), 10, time.Minute)
	assert.Error(t, err)
	assert.Zero(t, n)
}

func TestConnectorRecords_PayloadOrPrincipalUnreadable_FailsTheAttempt(t *testing.T) {
	r := newRecordsRig(t, 1)
	r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(&idempotency.Record{Pending: "c"}, nil)
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte("{")}, nil)
	_, err := r.svc.Pass(context.Background(), 10, time.Minute)
	assert.Error(t, err, "a payload that is not JSON")

	r = newRecordsRig(t, 1)
	r.idem.EXPECT().Lookup(gomock.Any(), r.row.TenantID, r.row.Key).Return(&idempotency.Record{Pending: "c"}, nil)
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte(`{"tender_id":"` + uuid.NewString() + `"}`)}, nil)
	r.principals.EXPECT().Principal(gomock.Any(), r.row.TenantID).Return(portauth.Principal{}, errcode.New(errcode.AutomationPrincipalUnavailable, ""))
	_, err = r.svc.Pass(context.Background(), 10, time.Minute)
	requireCode(t, err, errcode.AutomationPrincipalUnavailable)
	assert.True(t, strings.Contains(err.Error(), r.row.Key))
}
