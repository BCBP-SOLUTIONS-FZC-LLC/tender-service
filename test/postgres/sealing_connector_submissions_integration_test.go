//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// flakyDataKeys fails the data key request while down is set.
type flakyDataKeys struct {
	*keyBook
	down atomic.Bool
}

func (k *flakyDataKeys) RecordsDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	if k.down.Load() {
		return nil, errors.New("key service down")
	}
	return k.keyBook.RecordsDataKey(ctx, tenant, table, row)
}

type connectorEnv struct {
	*subEnv
	intake    *svcseal.ConnectorIntake
	records   *svcseal.ConnectorRecords
	keys      *flakyDataKeys
	principal uuid.UUID
}

func newConnectorEnv(t *testing.T) *connectorEnv {
	t.Helper()
	e := newSubEnv(t)
	app, loop := tenantPool(t, postgres.RoleApp), tenantPool(t, postgres.RoleLoop)
	prof, err := profile.Parse([]byte(`{"intake_flow":{"submission_nodes":{"SendMail":"clarification","SendOffer":"main_offer"}}}`))
	require.NoError(t, err)
	tx := postgres.NewTransactor(app)
	recorder := svclc.NewRecorder(pglc.NewStore(app), pgevidence.NewLog(), "test")
	c := &connectorEnv{subEnv: e, keys: &flakyDataKeys{keyBook: e.dataKeys}, principal: uuid.New()}
	c.intake = svcseal.NewConnectorIntake(svcseal.ConnectorIntakeDeps{Idem: pgidem.NewStore(), Profiles: fixedProfile{prof}, Crypto: openCrypto{}, Failures: recorder})
	submissions := svcseal.NewSubmissions(svcseal.SubmissionDeps{
		Tx: tx, Store: pgseal.NewStore(app), Tenders: e.lock, Sealer: newRecordSealer(e.stamps, decisionStamps{}), RecordKeys: c.keys, Sealed: e.sealed,
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), LockYears: 10,
		Authoring: svcauth.New(svcauth.Deps{Store: pgauth.NewStore(app), Reads: pgauth.NewStore(app)}),
	})
	c.records = svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{Tx: tx, Claims: pgidem.NewClaims(loop), Idem: pgidem.NewStore(), Crypto: openCrypto{},
		Principals: fixedPrincipal{id: c.principal}, Submissions: submissions, Failures: recorder})
	return c
}

type fixedPartners []commercial.PartnerRole

func (p fixedPartners) PartnerRoles(context.Context, uuid.UUID, uuid.UUID) ([]commercial.PartnerRole, error) {
	return p, nil
}

// The job's records run on the loop role, which row-level security answers only with the item's tenant.
func TestConnectorRecordSealsTheOpenGapsItemsAndPartners(t *testing.T) {
	c := newConnectorEnv(t)
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	partner, gap, item := uuid.New(), uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, 'required_document', 'bond', 'p')`, gap, c.id.TenantID, c.tender)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO clarification_item (id, tenant_id, tender_id, round, raised_by_department_id,
		protected) VALUES ($1, $2, $3, 1, $4, 'p')`, item, c.id.TenantID, c.tender, engDept)
	require.NoError(t, err)
	submissions := svcseal.NewSubmissions(svcseal.SubmissionDeps{
		Tx: postgres.NewTransactor(loop), Store: pgseal.NewStore(loop), Tenders: svclc.NewLockGate(pglc.NewStore(loop)),
		Authoring: svcauth.New(svcauth.Deps{Store: store, Reads: store}), Partners: fixedPartners{{ID: partner, Role: "consortium_member"}},
		Sealer: newRecordSealer(c.stamps, decisionStamps{}), RecordKeys: c.keys, Sealed: c.sealed, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), LockYears: 10,
	})
	records := svcseal.NewConnectorRecords(svcseal.ConnectorRecordsDeps{Tx: postgres.NewTransactor(loop), Claims: pgidem.NewClaims(loop),
		Idem: pgidem.NewStore(), Crypto: openCrypto{}, Principals: fixedPrincipal{id: c.principal}, Submissions: submissions,
		Failures: svclc.NewRecorder(pglc.NewStore(loop), pgevidence.NewLog(), "test")})
	st := c.step("SendMail", sendOutputs)
	c.deliver(t, st)

	_, err = records.Pass(context.Background(), 10, 0)

	require.NoError(t, err)
	got := c.records_(t)
	require.Len(t, got, 1)
	sealed := c.open(t, got[0])
	assert.Equal(t, []any{map[string]any{"gap_id": gap.String(), "source": "required_document", "subject_key": "bond"}}, sealed["open_gaps"])
	assert.Equal(t, []any{map[string]any{"item_id": item.String(), "state": "drafted", "round": float64(1)}}, sealed["unresolved_register_items"])
	assert.Equal(t, []any{map[string]any{"partner_id": partner.String(), "role": "consortium_member"}}, sealed["partners"])
}

func (c *connectorEnv) step(node string, outputs string) svcseal.ConnectorStep {
	st := svcseal.ConnectorStep{TenantID: c.id.TenantID, TenderID: c.tender, StageID: uuid.New(), TaskID: uuid.New(), NodeKey: node,
		ConnectorType: "send-email", At: time.Now().UTC()}
	if outputs != "" {
		st.Outputs = json.RawMessage(outputs)
	}
	return st
}

// deliver runs the handler of an event: the read before the transaction, then the inbox transaction.
func (c *connectorEnv) deliver(t *testing.T, st svcseal.ConnectorStep) {
	t.Helper()
	p, err := c.intake.Prepare(c.ctx, st)
	require.NoError(t, err)
	err = postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTenantTx(c.ctx, st.TenantID, func(ctx context.Context) error {
		return c.intake.Apply(ctx, st, p)
	})
	require.NoError(t, err)
}

// pass is one run of the job with a lease that has already passed, so the next run claims the row again.
func (c *connectorEnv) pass() (int, error) { return c.records.Pass(c.ctx, 10, 0) }

type connectorRow struct {
	status    *int
	resType   *string
	attempts  int
	protected bool
	exists    bool
}

func (c *connectorEnv) row(t *testing.T, task uuid.UUID) connectorRow {
	t.Helper()
	var r connectorRow
	rows, err := admin(t).Query(context.Background(), `SELECT response_status, result_type, attempts, pending_protected IS NOT NULL
		FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, c.id.TenantID, task.String())
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		r.exists = true
		require.NoError(t, rows.Scan(&r.status, &r.resType, &r.attempts, &r.protected))
	}
	require.NoError(t, rows.Err())
	return r
}

func (c *connectorEnv) records_(t *testing.T) []sealing.Submission {
	t.Helper()
	got, _, err := c.submissions.List(c.ctx, c.id, c.tender, sealing.SubmissionFilter{Limit: 50, IncludeCorrected: true})
	require.NoError(t, err)
	return got
}

func (c *connectorEnv) failures(t *testing.T, task uuid.UUID) (count int, code string) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT error_code FROM terminal_failure
		WHERE tenant_id = $1 AND operation = 'connector_submission_record' AND subject_id = $2`, c.id.TenantID, task)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		count++
		require.NoError(t, rows.Scan(&code))
	}
	require.NoError(t, rows.Err())
	return count, code
}

const sendOutputs = `{"recipients":["a@x.example","b@x.example"],"attachments":[{"name":"q.pdf","sha256":"` +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `"}],"messageId":"<m1>"}`

func TestConnectorStepIsRecordedAsASubmissionRecord(t *testing.T) {
	c := newConnectorEnv(t)
	st := c.step("SendMail", sendOutputs)
	c.deliver(t, st)

	row := c.row(t, st.TaskID)
	require.True(t, row.exists)
	assert.Nil(t, row.status, "the row waits for the job")
	require.NotNil(t, row.resType)
	assert.Equal(t, "connector_submission", *row.resType)
	assert.True(t, row.protected, "the fields wait as ciphertext")
	assert.Empty(t, c.records_(t), "the handler records nothing itself")

	n, err := c.pass()
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	got := c.records_(t)
	require.Len(t, got, 1)
	rec := got[0]
	assert.Equal(t, sealing.SourceConnector, rec.Source)
	assert.Equal(t, sealing.SubmissionClarification, rec.Kind)
	assert.Equal(t, "email", rec.Channel)
	assert.Equal(t, c.principal, rec.IssuedBy)
	assert.Contains(t, rec.SealedObjectKey, "/submissions/")
	sealed := c.open(t, rec)
	assert.ElementsMatch(t, []any{"a@x.example", "b@x.example"}, sealed["recipients"])
	attachments, _ := sealed["attachments"].([]any)
	require.Len(t, attachments, 1)
	assert.Equal(t, "q.pdf", attachments[0].(map[string]any)["name"])
	assert.Equal(t, st.TaskID.String(), sealed["task_id"])

	row = c.row(t, st.TaskID)
	require.NotNil(t, row.status)
	assert.Equal(t, 201, *row.status)
	assert.False(t, row.protected, "the ciphertext is cleared")
	assert.Equal(t, 1, row.attempts)
	assert.Contains(t, outboxTypes(t, c.tender.String()), "TenderSubmissionIssued")
	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2 AND entry_type = 'SubmissionRecorded'`,
		c.id.TenantID, c.tender).Scan(&entries))
	assert.Equal(t, 1, entries)

	n, err = c.pass()
	require.NoError(t, err)
	assert.Zero(t, n, "a completed row is not claimed again")
}

func TestConnectorStepRepeatChangesNothing(t *testing.T) {
	c := newConnectorEnv(t)
	st := c.step("SendMail", sendOutputs)
	c.deliver(t, st)
	c.deliver(t, st)
	_, err := c.pass()
	require.NoError(t, err)
	c.deliver(t, st)
	_, err = c.pass()
	require.NoError(t, err)

	assert.Len(t, c.records_(t), 1, "the task id keys the record")
	assert.Equal(t, 1, c.row(t, st.TaskID).attempts)
}

func TestConnectorStepOfAnUnmappedNodeIsIgnored(t *testing.T) {
	c := newConnectorEnv(t)
	st := c.step("Elsewhere", sendOutputs)
	c.deliver(t, st)

	assert.False(t, c.row(t, st.TaskID).exists)
	count, _ := c.failures(t, st.TaskID)
	assert.Zero(t, count)
}

func TestConnectorStepThatCannotMakeARecordWritesOneTerminalFailure(t *testing.T) {
	cases := map[string]struct {
		node, outputs, connector, code string
	}{
		"no mapped outputs":           {"SendMail", "", "send-email", "NO_MAPPED_OUTPUTS"},
		"no recipients":               {"SendMail", `{"attachments":[]}`, "send-email", "OUTPUTS_INVALID"},
		"no attachments key":          {"SendMail", `{"recipients":["a@x.example"]}`, "send-email", "ATTACHMENTS_UNKNOWN"},
		"a connector with no channel": {"SendMail", sendOutputs, "http-call", "NO_CHANNEL"},
		"a kind that needs a proof":   {"SendOffer", sendOutputs, "send-email", "KIND_UNSUPPORTED"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newConnectorEnv(t)
			st := c.step(tc.node, tc.outputs)
			st.ConnectorType = tc.connector
			c.deliver(t, st)
			c.deliver(t, st)

			count, code := c.failures(t, st.TaskID)
			assert.Equal(t, 1, count, "a repeat writes no second record")
			assert.Equal(t, tc.code, code)
			row := c.row(t, st.TaskID)
			require.NotNil(t, row.status)
			assert.Equal(t, 422, *row.status)
			n, err := c.pass()
			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Empty(t, c.records_(t))
		})
	}
}

func TestConnectorStepOnAClosedTenderIsStillRecorded(t *testing.T) {
	c := newConnectorEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, c.tender)
	require.NoError(t, err)
	st := c.step("SendMail", sendOutputs)
	c.deliver(t, st)
	n, err := c.pass()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Len(t, c.records_(t), 1, "the issue happened")
	assert.Equal(t, "lost", tenderState(t, c.tender), "a clarification moves no Tender state")
}

func TestConnectorRecordWaitsOutAKeyServiceFailure(t *testing.T) {
	c := newConnectorEnv(t)
	st := c.step("SendMail", sendOutputs)
	c.deliver(t, st)

	c.keys.down.Store(true)
	n, err := c.pass()
	require.Error(t, err)
	assert.Zero(t, n)
	row := c.row(t, st.TaskID)
	assert.Nil(t, row.status, "the row stays for the next run")
	assert.True(t, row.protected)
	assert.Equal(t, 1, row.attempts)
	assert.Empty(t, c.records_(t))

	c.keys.down.Store(false)
	n, err = c.pass()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Len(t, c.records_(t), 1)
	assert.Equal(t, 2, c.row(t, st.TaskID).attempts)
}

func TestConnectorRecordGivesUpAtTheTwentyFourthAttempt(t *testing.T) {
	c := newConnectorEnv(t)
	failing := c.step("SendMail", sendOutputs)
	other := c.step("SendMail", sendOutputs)
	c.deliver(t, failing)
	c.keys.down.Store(true)
	for attempt := 1; attempt < 24; attempt++ {
		_, err := c.pass()
		require.Error(t, err, "attempt %d", attempt)
		count, _ := c.failures(t, failing.TaskID)
		require.Zero(t, count, "no terminal failure before the bound (attempt %d)", attempt)
		assert.Nil(t, c.row(t, failing.TaskID).status)
	}
	_, err := c.pass()
	require.Error(t, err)

	count, code := c.failures(t, failing.TaskID)
	assert.Equal(t, 1, count)
	assert.Equal(t, "CONNECTOR_RECORD_FAILED", code)
	row := c.row(t, failing.TaskID)
	require.NotNil(t, row.status, "the completed row ends the claims and lets the pruning job delete it")
	assert.Equal(t, 500, *row.status)
	assert.Equal(t, 24, row.attempts)

	// A later row is unaffected, and the given-up row is claimed no more.
	c.keys.down.Store(false)
	c.deliver(t, other)
	n, err := c.pass()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 24, c.row(t, failing.TaskID).attempts)
	got := c.records_(t)
	require.Len(t, got, 1)
	assert.Equal(t, 1, c.row(t, other.TaskID).attempts)
}

func TestConnectorRecordReusesAnObjectALostAttemptStored(t *testing.T) {
	c := newConnectorEnv(t)
	st := c.step("SendMail", sendOutputs)
	c.deliver(t, st)
	id := uuid.NewSHA1(c.id.TenantID, []byte("connector-submission:"+st.TaskID.String()))
	key := "tenants/" + c.id.TenantID.String() + "/submissions/" + id.String() + "/record.json"
	sealedAt := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, c.sealed.PutSealed(c.ctx, key, []byte("stored by the lost attempt"), sealedAt.AddDate(10, 0, 0), map[string]string{
		"key-version": "2", "sealed-at": sealedAt.Format(time.RFC3339Nano), "sealed-hash": "earlier-attempt-hash", "seal-version": "1", "tsa-profile": "platform",
	}))
	signsBefore := c.stamps.signs

	n, err := c.pass()
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	got := c.records_(t)
	require.Len(t, got, 1)
	assert.Equal(t, key, got[0].SealedObjectKey)
	assert.Equal(t, "earlier-attempt-hash", got[0].SealedHash, "the record points at the stored object")
	assert.Equal(t, signsBefore, c.stamps.signs, "an existing object is not sealed again")
	assert.Equal(t, strconv.Itoa(2), strconv.Itoa(got[0].SealKeyVersion))
}
