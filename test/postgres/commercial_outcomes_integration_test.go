//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	commercialhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// ocEnv is an accepted Tender with the outcome and security hooks on the lifecycle service, as cmd/server wires them.
type ocEnv struct {
	tenant, tender, client uuid.UUID
	id                     identity.Identity
	ctx                    context.Context
	tenders                *svclc.Tenders
	outcomes               *svccomm.Outcomes
	writes                 *write.Runner
	// level is the grant level the Tender ACL answers for a restricted Tender.
	level access.Level
}

// ocWire puts the Commercial hooks on the lifecycle service and answers the outcome service behind them.
func ocWire(t *testing.T, tenders *svclc.Tenders) *svccomm.Outcomes {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{
		Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	})
	securities := svccomm.NewSecurities(svccomm.SecurityDeps{Tx: postgres.NewTransactor(pool), Store: pgcomm.NewStore(pool), Evidence: pgevidence.NewLog()})
	tenders.WithClosedHook(securities).WithOutcomeHook(outcomes)
	return outcomes
}

// ocPrepare gives the Tender what the record copies: a client, sector, region, estimate and bid cost.
func ocPrepare(t *testing.T, tenant, tender uuid.UUID) uuid.UUID {
	t.Helper()
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Client', 'owner', 1, 0)`, client, tenant)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET client_id = $2, sector = 'infrastructure', region = 'gcc',
		estimated_value = 100000, estimated_value_currency = 'AED', bid_cost_hours = 40.5, bid_cost_amount = 5000.25, bid_cost_currency = 'AED'
		WHERE id = $1`, tender, client)
	require.NoError(t, err)
	return client
}

func newOcEnv(t *testing.T, states ...string) *ocEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	e := &ocEnv{tenant: tenant, tender: tender, client: ocPrepare(t, tenant, tender), ctx: asTenant(tenant), level: access.LevelApprove,
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	for _, s := range states {
		setTenderState(t, tender, s)
	}
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
			return access.Grant{Level: e.level}, nil
		}).AnyTimes()
	e.writes = write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
	e.tenders = svclc.NewTenders(svclc.NewAccess(systemDepartments(ctrl), grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
	e.outcomes = ocWire(t, e.tenders)
	return e
}

func ocKey() *write.Key {
	k := uuid.NewString()
	return &write.Key{Value: k, Fingerprint: k}
}

// ocRow is the outcome record of a Tender as the database holds it.
type ocRow struct {
	ID                                   uuid.UUID
	ClientID                             *uuid.UUID
	Sector, Region                       *string
	FinalState, ClosedOn                 string
	SubmittedAt                          *time.Time
	Reason, Estimated, Awarded, Currency *string
	Hours, Amount                        *string
	Competitors                          string
	Restricted                           bool
	Version, ChainSeq                    int64
}

func ocRead(t *testing.T, tender uuid.UUID) (ocRow, bool) {
	t.Helper()
	var r ocRow
	err := admin(t).QueryRow(context.Background(), `SELECT id, client_id, sector, region, final_state::text, closed_on::text, submitted_at,
		reason_category, estimated_value::text, awarded_value::text, currency::text, bid_cost_hours::text, bid_cost_amount::text, competitors::text,
		restricted, record_version, chain_seq FROM tender_outcome WHERE tender_id = $1`, tender).Scan(&r.ID, &r.ClientID, &r.Sector, &r.Region,
		&r.FinalState, &r.ClosedOn, &r.SubmittedAt, &r.Reason, &r.Estimated, &r.Awarded, &r.Currency, &r.Hours, &r.Amount, &r.Competitors,
		&r.Restricted, &r.Version, &r.ChainSeq)
	if err != nil {
		return ocRow{}, false
	}
	return r, true
}

func ocMustRead(t *testing.T, tender uuid.UUID) ocRow {
	t.Helper()
	r, ok := ocRead(t, tender)
	require.True(t, ok, "the Tender has an outcome record")
	return r
}

// ocEvents reads the Tender's TenderOutcomeRecorded payloads in order.
func ocEvents(t *testing.T, tender uuid.UUID) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT (payload::jsonb -> 'data')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderOutcomeRecorded' ORDER BY ordering_seq`, tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var p map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &p))
		out = append(out, p)
	}
	require.NoError(t, rows.Err())
	return out
}

// ocWritten reads the sequences and payloads of the Tender's OutcomeWritten entries in order.
func ocWritten(t *testing.T, tender uuid.UUID) (seqs []int64, payloads []map[string]any) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT seq, payload::text FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'OutcomeWritten' ORDER BY seq`, tender)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var raw string
		require.NoError(t, rows.Scan(&seq, &raw))
		var p map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &p))
		seqs, payloads = append(seqs, seq), append(payloads, p)
	}
	require.NoError(t, rows.Err())
	return seqs, payloads
}

// ocAssertAnnounced checks that the last write of the record appended OutcomeWritten and enqueued the event with the
// record as it stands and the entry's sequence (§7.6.12 rule 9), and answers the number of writes so far.
func ocAssertAnnounced(t *testing.T, tender uuid.UUID, row ocRow) int {
	t.Helper()
	seqs, payloads := ocWritten(t, tender)
	events := ocEvents(t, tender)
	require.NotEmpty(t, seqs, "OutcomeWritten is appended")
	require.Len(t, events, len(seqs), "one event for each entry")
	last, ev := len(seqs)-1, events[len(events)-1]
	assert.Equal(t, row.ChainSeq, seqs[last], "the record keeps the sequence of its last entry")
	assert.Equal(t, row.FinalState, payloads[last]["final_state"])
	assert.Equal(t, tender.String(), payloads[last]["tender_id"])
	assert.EqualValues(t, row.ChainSeq, ev["chain_seq"], "the event carries the record's chain_seq")
	assert.EqualValues(t, row.Version, ev["record_version"])
	assert.Equal(t, row.ID.String(), ev["outcome_id"])
	assert.Equal(t, tender.String(), ev["tender_id"])
	assert.Equal(t, row.FinalState, ev["final_state"])
	assert.Equal(t, row.ClosedOn, ev["closed_on"])
	assert.Equal(t, row.Restricted, ev["restricted"])
	assert.NotEmpty(t, ev["occurred_at"])
	var competitors []any
	require.NoError(t, json.Unmarshal([]byte(row.Competitors), &competitors))
	assert.Equal(t, competitors, ev["competitors"])
	return len(seqs)
}

// ocStateDate is the date of the Tender's last state change in UTC, read from the database that stamped it.
func ocStateDate(t *testing.T, tender uuid.UUID) string {
	t.Helper()
	var d string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (state_changed_at AT TIME ZONE 'UTC')::date::text FROM tender WHERE id = $1`, tender).Scan(&d))
	return d
}

// ocSubmission inserts a main_offer Submission record, which the replica role lets stand without the package and proof
// rows its keys name, and answers its id.
func ocSubmission(t *testing.T, tenant, tender uuid.UUID, sent time.Time, corrects *uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id, corrects_submission_id,
		proof_document_version_id, proof_kind, submission_package_id, submission_package_hash, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, 'main_offer', 'portal', $4, $5, $6, $7, 'portal_receipt', $8, 'h', 'k', 'h', 1, $4)`,
		id, tenant, tender, sent, uuid.New(), corrects, uuid.New(), uuid.New())
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return id
}

func ocCompetitors() []sealing.Competitor {
	return []sealing.Competitor{
		{Name: "Acme Build", Price: new("90000.00"), Currency: new("AED"), Rank: new(1)},
		{Name: "Beta Works", Rank: new(2)},
	}
}

const ocCompetitorsJSON = `[{"name":"Acme Build","price":"90000.00","currency":"AED","rank":1},{"name":"Beta Works","rank":2}]`

// ocSecurityStates reads the status and release flag of the Tender's security records, by id.
func ocSecurityStates(t *testing.T, ids ...uuid.UUID) map[uuid.UUID]fxRow {
	t.Helper()
	out := map[uuid.UUID]fxRow{}
	for _, id := range ids {
		out[id] = fxRead(t, id)
	}
	return out
}

func ocCancelled(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	return fxCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SecurityCancelled'`, tender)
}

func TestOcWithdrawalRecordsTheOutcomeAndClosesTheSecurities(t *testing.T) {
	e := newOcEnv(t, "active")
	early, late := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC), time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	ocSubmission(t, e.tenant, e.tender, late, nil)
	wrong := ocSubmission(t, e.tenant, e.tender, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC), nil)
	ocSubmission(t, e.tenant, e.tender, early, &wrong)
	requested := fxSecurity(t, e.tenant, e.tender, "performance_bond", "requested", "")
	requestedBond := fxSecurity(t, e.tenant, e.tender, "bid_bond", "requested", "")
	held := fxSecurity(t, e.tenant, e.tender, "bid_bond", "received", "2027-03-10")
	heldOther := fxSecurity(t, e.tenant, e.tender, "performance_bond", "received", "2027-03-10")

	_, _, err := e.tenders.CounterpartyWithdrawal(e.ctx, e.id, ocKey(), e.tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut",
		ReasonCategory: new("client_budget")})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "withdrawn", row.FinalState)
	assert.Equal(t, ocStateDate(t, e.tender), row.ClosedOn, "a terminal state closes on the date of the move in UTC (rule 4)")
	assert.Equal(t, e.client, *row.ClientID)
	assert.Equal(t, "infrastructure", *row.Sector)
	assert.Equal(t, "gcc", *row.Region)
	assert.Equal(t, "client_budget", *row.Reason, "the withdrawal request's reason category (rule 5)")
	require.NotNil(t, row.SubmittedAt)
	assert.True(t, row.SubmittedAt.Equal(early), "the earliest sent time among the current main offers: the corrected record does not count (rule 3)")
	assert.Equal(t, "100000.00", *row.Estimated)
	assert.Nil(t, row.Awarded)
	assert.Equal(t, "AED", *row.Currency)
	assert.Equal(t, "40.50", *row.Hours)
	assert.Equal(t, "5000.25", *row.Amount, "the bid cost amount is copied as stored (rule 8)")
	assert.JSONEq(t, `[]`, row.Competitors)
	assert.False(t, row.Restricted)
	assert.EqualValues(t, 1, row.Version)
	assert.Equal(t, 1, ocAssertAnnounced(t, e.tender, row))

	got := ocSecurityStates(t, requested, requestedBond, held, heldOther)
	assert.Equal(t, "cancelled", got[requested].Status, "a requested record is cancelled (§7.6.15 rule 1)")
	assert.Equal(t, "cancelled", got[requestedBond].Status)
	assert.Equal(t, "received", got[held].Status, "a record that holds an instrument is not cancelled (rule 3)")
	assert.True(t, got[held].ReleaseDue, "a withdrawal marks the bid bonds for release (rule 4)")
	assert.False(t, got[heldOther].ReleaseDue, "only bid bonds are marked")
	assert.Equal(t, 2, ocCancelled(t, e.tender), "one SecurityCancelled for each cancelled record")
}

func TestOcLapseConfirmationRecordsTheOutcome(t *testing.T) {
	e := newOcEnv(t, "active")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state_changed_at = '2026-01-01T00:00:00Z',
		submission_deadline = '2026-01-15T00:00:00Z', lapse_proposed_at = '2026-02-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	requested := fxSecurity(t, e.tenant, e.tender, "bid_bond", "requested", "")
	held := fxSecurity(t, e.tenant, e.tender, "bid_bond", "submitted", "2027-03-10")

	_, _, err = e.tenders.ConfirmLapse(e.ctx, e.id, ocKey(), e.tender, svclc.Lapse{ReasonCategory: new("deadline_missed")})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "lapsed", row.FinalState)
	assert.Equal(t, "deadline_missed", *row.Reason, "the lapse confirmation's reason category (rule 5)")
	assert.Equal(t, ocStateDate(t, e.tender), row.ClosedOn)
	assert.Nil(t, row.SubmittedAt, "nothing was submitted (rule 3)")
	ocAssertAnnounced(t, e.tender, row)
	got := ocSecurityStates(t, requested, held)
	assert.Equal(t, "cancelled", got[requested].Status)
	assert.True(t, got[held].ReleaseDue, "a lapse marks the bid bonds for release")
}

func TestOcLapseOfASubmittedTenderRecordsWhenTheOfferWasSent(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state_changed_at = '2026-01-01T00:00:00Z',
		offer_valid_until = '2026-01-15T00:00:00Z', lapse_proposed_at = '2026-02-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	sent := time.Date(2025, 12, 20, 8, 0, 0, 0, time.UTC)
	ocSubmission(t, e.tenant, e.tender, sent, nil)

	_, _, err = e.tenders.ConfirmLapse(e.ctx, e.id, ocKey(), e.tender, svclc.Lapse{})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	require.NotNil(t, row.SubmittedAt)
	assert.True(t, row.SubmittedAt.Equal(sent), "the first main offer's sent time")
}

func TestOcLapseWithoutAReasonCategoryLeavesItNull(t *testing.T) {
	e := newOcEnv(t, "active")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state_changed_at = '2026-01-01T00:00:00Z',
		submission_deadline = '2026-01-15T00:00:00Z', lapse_proposed_at = '2026-02-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)

	_, _, err = e.tenders.ConfirmLapse(e.ctx, e.id, ocKey(), e.tender, svclc.Lapse{})
	require.NoError(t, err)

	assert.Nil(t, ocMustRead(t, e.tender).Reason, "a request that names none leaves it null (rule 5)")
}

// ocDecisions is the decision service over a Tender whose lifecycle service carries the Commercial hooks.
func ocDecisions(t *testing.T, approvals string) (*decisionEnv, *svccomm.Outcomes) {
	t.Helper()
	d := newDecisionEnv(t, approvals)
	return d, ocWire(t, d.tenders)
}

func TestOcRejectionRecordsTheOutcomeWithTheDecisionsReason(t *testing.T) {
	d, _ := ocDecisions(t, "")
	setTenderState(t, d.tender, "received")
	requested := fxSecurity(t, d.id.TenantID, d.tender, "bid_bond", "requested", "")
	held := fxSecurity(t, d.id.TenantID, d.tender, "bid_bond", "received", "2027-03-10")

	_, _, err := d.take("oc-reject", svcseal.TakeInput{Kind: sealing.KindReject, Outcome: "reject", ReasonCategory: new("out_of_scope")})
	require.NoError(t, err)

	row := ocMustRead(t, d.tender)
	assert.Equal(t, "rejected", row.FinalState)
	assert.Equal(t, "out_of_scope", *row.Reason, "the decision's reason category (rule 5)")
	assert.Equal(t, ocStateDate(t, d.tender), row.ClosedOn)
	assert.Equal(t, "100000.00", *row.Estimated)
	ocAssertAnnounced(t, d.tender, row)
	got := ocSecurityStates(t, requested, held)
	assert.Equal(t, "cancelled", got[requested].Status)
	assert.False(t, got[held].ReleaseDue, "a rejection does not mark the bid bonds for release (§7.6.15 rule 4)")
}

func TestOcDeclineDecisionRecordsTheOutcome(t *testing.T) {
	d, _ := ocDecisions(t, "")

	_, _, err := d.take("oc-no-bid", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid", ReasonCategory: new("no_capacity")})
	require.NoError(t, err)

	row := ocMustRead(t, d.tender)
	assert.Equal(t, "declined", row.FinalState)
	assert.Equal(t, "no_capacity", *row.Reason)
	ocAssertAnnounced(t, d.tender, row)
}

func TestOcWithdrawalDecisionNamesTheCompany(t *testing.T) {
	d, _ := ocDecisions(t, "")

	_, _, err := d.take("oc-withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)

	row := ocMustRead(t, d.tender)
	assert.Equal(t, "withdrawn", row.FinalState)
	assert.Equal(t, "company", ocLastEvent(t, d.tender)["withdrawn_by"], "a sealed withdrawal is the company's own (rule 16)")
}

func TestOcDeclineApprovedByTheLastApproverRecordsTheOutcome(t *testing.T) {
	d, _ := ocDecisions(t, `{"no_bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	awaiting, _, err := d.take("oc-await", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid", ReasonCategory: new("no_capacity")})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, awaiting.State)
	_, ok := ocRead(t, d.tender)
	assert.False(t, ok, "nothing is recorded while the decision waits")

	sealed, err := d.approve(d.approver(nil, identity.LevelApprover), "oc-approve", awaiting, nil)
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionSealed, sealed.State)

	row := ocMustRead(t, d.tender)
	assert.Equal(t, "declined", row.FinalState)
	assert.Equal(t, "no_capacity", *row.Reason, "the reason category is read from the stored decision at the last approval")
	ocAssertAnnounced(t, d.tender, row)
}

func TestOcClosingDecisionsKeepTheirReasonCategory(t *testing.T) {
	cases := []struct {
		name    string
		kind    sealing.DecisionKind
		outcome string
		stage   string
		state   string
	}{
		{"a withdrawal", sealing.KindWithdraw, "withdraw", "", "withdrawn"},
		{"a declined expression of interest", sealing.KindEOIResponse, "decline", "expression_of_interest", "declined"},
		{"a declined prequalification", sealing.KindPrequalificationPursue, "decline", "prequalification", "declined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := ocDecisions(t, "")
			if tc.stage != "" {
				insertStage(t, d.id.TenantID, d.tender, tc.stage, false)
			}

			_, _, err := d.take("oc-close", svcseal.TakeInput{Kind: tc.kind, Outcome: tc.outcome, ReasonCategory: new("no_capacity")})
			require.NoError(t, err)

			row := ocMustRead(t, d.tender)
			assert.Equal(t, tc.state, row.FinalState)
			require.NotNil(t, row.Reason)
			assert.Equal(t, "no_capacity", *row.Reason)
		})
	}
}

// ocResponses is the response service over the same lifecycle service as the env, with the outcome corrections.
func ocResponses(t *testing.T, e *ocEnv) *svcseal.Responses {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	prof, err := profile.Parse([]byte(respProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), e.tenant).Return(prof, nil).AnyTimes()
	engine := &respEngine{live: map[uuid.UUID][]string{}}
	return svcseal.NewResponses(svcseal.ResponseDeps{
		Tx: postgres.NewTransactor(pool), Store: pgseal.NewStore(pool), Refs: pgseal.NewStore(pool), Tenders: svclc.NewGate(e.tenders), Moves: e.tenders,
		Reader: engine, Engine: engine, Profiles: profiles, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "counterparty_response"),
		Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: e.writes,
	}).WithOutcomes(e.outcomes)
}

func (e *ocEnv) record(t *testing.T, svc *svcseal.Responses, in svcseal.ResponseInput) svcseal.Response {
	t.Helper()
	in.ReceivedAt = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	got, _, err := svc.Record(e.ctx, e.id, ocKey(), e.tender, in)
	require.NoError(t, err)
	return got
}

func TestOcUnfavourableAwardRecordsALostOutcome(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	ocSubmission(t, e.tenant, e.tender, time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), nil)
	requested := fxSecurity(t, e.tenant, e.tender, "performance_bond", "requested", "")
	held := fxSecurity(t, e.tenant, e.tender, "bid_bond", "submitted", "2027-03-10")

	e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(false), AwardedOn: new("2026-12-03"),
		ReasonCategory: new("price"), Competitors: ocCompetitors()})

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "lost", row.FinalState)
	assert.Equal(t, ocStateDate(t, e.tender), row.ClosedOn, "a terminal state closes on the date of the move, not the award date (rule 4)")
	assert.Equal(t, "price", *row.Reason)
	assert.JSONEq(t, ocCompetitorsJSON, row.Competitors, "the competitors come from the award response (rule 6)")
	assert.Nil(t, row.Awarded)
	assert.Equal(t, "100000.00", *row.Estimated)
	assert.NotNil(t, row.SubmittedAt)
	ocAssertAnnounced(t, e.tender, row)
	got := ocSecurityStates(t, requested, held)
	assert.Equal(t, "cancelled", got[requested].Status)
	assert.True(t, got[held].ReleaseDue, "a loss marks the bid bonds for release")
}

func TestOcFavourableAwardOfATenderAlreadyWonWritesNoRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted", "won")
	svc := ocResponses(t, e)

	ocWon(t, e, svc, "AED")

	_, written := ocRead(t, e.tender)
	assert.False(t, written, "only the move to Won writes the record")
	assert.Empty(t, ocEvents(t, e.tender))
}

func TestOcUnfavourableQualificationRecordsALostOutcome(t *testing.T) {
	e := newOcEnv(t)
	ocBidCost(t, e)
	svc := ocResponses(t, e)

	e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: new(false), ReasonCategory: new("experience")})

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "lost", row.FinalState)
	assert.Equal(t, "experience", *row.Reason, "the response's reason category (rule 5)")
	assert.JSONEq(t, `[]`, row.Competitors)
	ocAssertAnnounced(t, e.tender, row)
}

// ocWon moves a Submitted Tender to Won through a favourable letter of award and answers the award response.
func ocWon(t *testing.T, e *ocEnv, svc *svcseal.Responses, currency string) svcseal.Response {
	t.Helper()
	return e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
		AwardedOn: new("2026-12-03"), ContractValue: new("2500000.50"), Currency: &currency, ReasonCategory: new("best_value"),
		Competitors: ocCompetitors()})
}

func TestOcFavourableAwardRecordsAWonOutcome(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	requested := fxSecurity(t, e.tenant, e.tender, "performance_bond", "requested", "")

	ocWon(t, e, svc, "AED")

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "won", row.FinalState)
	assert.Equal(t, "2026-12-03", row.ClosedOn, "Won closes on the award date (rule 4)")
	assert.Equal(t, "2500000.50", *row.Awarded)
	assert.Equal(t, "AED", *row.Currency)
	assert.Equal(t, "100000.00", *row.Estimated, "an award in the estimate's currency keeps the estimate (rule 7)")
	assert.Equal(t, "best_value", *row.Reason)
	assert.JSONEq(t, ocCompetitorsJSON, row.Competitors)
	assert.Equal(t, 1, ocAssertAnnounced(t, e.tender, row))
	assert.Equal(t, "requested", ocSecurityStates(t, requested)[requested].Status, "a Won Tender cancels nothing")
}

func TestOcAwardInAnotherCurrencyEmptiesTheEstimate(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)

	ocWon(t, e, svc, "USD")

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "2500000.50", *row.Awarded)
	assert.Equal(t, "USD", *row.Currency, "the record keeps the awarded value and its currency (rule 7)")
	assert.Nil(t, row.Estimated, "the row holds one currency")
	ocAssertAnnounced(t, e.tender, row)
}

func TestOcContractExecutionUpdatesTheWonRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	ocWon(t, e, svc, "AED")
	won := ocMustRead(t, e.tender)
	requested := fxSecurity(t, e.tenant, e.tender, "performance_bond", "requested", "")

	_, _, err := e.tenders.RecordContractExecution(e.ctx, e.id, ocKey(), e.tender, svclc.ContractExecution{ExecutedOn: "2026-12-10"})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "contracted", row.FinalState)
	assert.Equal(t, won.ID, row.ID, "the Won record is updated")
	assert.Equal(t, won.ClosedOn, row.ClosedOn, "the award date stays")
	assert.Equal(t, won.Awarded, row.Awarded)
	assert.EqualValues(t, won.Version+1, row.Version)
	assert.Equal(t, 2, ocAssertAnnounced(t, e.tender, row))
	assert.Equal(t, "requested", ocSecurityStates(t, requested)[requested].Status, "a Contracted Tender keeps its requested records (§7.6.15 rule 2)")
	assert.Zero(t, ocCancelled(t, e.tender))
}

func TestOcWithdrawalOfAWonTenderUpdatesTheWonRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	ocWon(t, e, svc, "AED")
	won := ocMustRead(t, e.tender)

	_, _, err := e.tenders.CounterpartyWithdrawal(e.ctx, e.id, ocKey(), e.tender, svclc.Withdrawal{Party: "Client", Reason: "funding withdrawn"})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "withdrawn", row.FinalState)
	assert.Equal(t, won.ID, row.ID, "the Won record is updated, not a second one inserted")
	assert.Equal(t, ocStateDate(t, e.tender), row.ClosedOn, "the date of the withdrawal (rule 10)")
	assert.Equal(t, "best_value", *row.Reason, "the award's reason stays")
	assert.EqualValues(t, won.Version+1, row.Version)
	assert.Equal(t, 2, ocAssertAnnounced(t, e.tender, row))
	assert.Equal(t, "counterparty", ocLastEvent(t, e.tender)["withdrawn_by"])
}

func ocLastEvent(t *testing.T, tender uuid.UUID) map[string]any {
	t.Helper()
	events := ocEvents(t, tender)
	require.NotEmpty(t, events)
	return events[len(events)-1]
}

func TestOcWonRecordKeepsTheBidCostByCategory(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	ocWon(t, e, ocResponses(t, e), "AED")

	want := map[string]any{"staff_time": "4000.25", "consultants": "1000.00", "printing_courier": "0.00", "bonds": "0.00"}
	ev := ocLastEvent(t, e.tender)
	assert.Equal(t, want, ev["bid_cost_by_category"], "the amounts the sum is made of (rule 8)")
	assert.NotContains(t, ev, "withdrawn_by", "nobody withdrew")
	got := ocAPI(t, e).do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/outcome", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, want, got["bid_cost_by_category"])

	_, err := admin(t).Exec(context.Background(), `UPDATE tender_outcome SET withdrawn_by = 'company' WHERE tender_id = $1`, e.tender)
	assert.ErrorContains(t, err, "tender_outcome_withdrawn_by_check", "only a withdrawn record names a party")

	_, _, err = e.tenders.RecordContractExecution(e.ctx, e.id, ocKey(), e.tender, svclc.ContractExecution{ExecutedOn: "2026-12-10"})
	require.NoError(t, err)
	got = ocAPI(t, e).do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/outcome", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "contracted", got["final_state"])
	assert.Equal(t, want, got["bid_cost_by_category"], "the record keeps the amounts after the contract")
}

func TestOcMissingWonRecordIsInsertedWhenTheTenderIsContracted(t *testing.T) {
	e := newOcEnv(t, "active", "submitted", "won")

	_, _, err := e.tenders.RecordContractExecution(e.ctx, e.id, ocKey(), e.tender, svclc.ContractExecution{ExecutedOn: "2026-12-10"})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "contracted", row.FinalState, "a full record is inserted when the Won record is missing")
	assert.Equal(t, "100000.00", *row.Estimated)
	assert.EqualValues(t, 2, row.Version, "inserted as won, then moved on in the same write")
	assert.Equal(t, 1, ocAssertAnnounced(t, e.tender, row), "one entry and one event for the write")
}

func TestOcSupersedingAwardUpdatesTheRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	award := ocWon(t, e, svc, "AED")
	won := ocMustRead(t, e.tender)
	require.NotNil(t, won.Estimated)

	_, _, err := svc.Correct(e.ctx, e.id, ocKey(), e.tender, award.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{
		Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"), AwardedOn: new("2026-12-05"),
		ContractValue: new("2400000.00"), Currency: new("USD"), ReasonCategory: new("technical_score"),
		Competitors: []sealing.Competitor{{Name: "Gamma Co", Rank: new(2)}}, ReceivedAt: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, won.ID, row.ID)
	assert.Equal(t, "won", row.FinalState, "a superseding response moves no state")
	assert.Equal(t, "2400000.00", *row.Awarded)
	assert.Equal(t, "USD", *row.Currency)
	assert.Nil(t, row.Estimated, "the one-currency rule applies to the corrected award (rule 7)")
	assert.Equal(t, "technical_score", *row.Reason)
	assert.JSONEq(t, `[{"name":"Gamma Co","rank":2}]`, row.Competitors)
	assert.Equal(t, "2026-12-05", row.ClosedOn, "the close date follows the corrected award date of a Won record (rule 11)")
	assert.EqualValues(t, won.Version+1, row.Version)
	assert.Equal(t, 2, ocAssertAnnounced(t, e.tender, row))
}

// correctAward corrects an award, keeping its favourable flag and award kind.
func (e *ocEnv) correctAward(t *testing.T, svc *svcseal.Responses, of svcseal.Response, value *string) svcseal.Response {
	t.Helper()
	in := svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: of.Favourable, AwardKind: of.AwardKind, AwardedOn: new("2026-12-08"),
		ContractValue: value, ReceivedAt: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	if value != nil {
		in.Currency = new("AED")
	}
	got, _, err := svc.Correct(e.ctx, e.id, ocKey(), e.tender, of.ID, svcseal.CorrectInput{ResponseInput: in})
	require.NoError(t, err)
	return got
}

// conditional records a conditional award, which leaves the Tender Submitted.
func (e *ocEnv) conditional(t *testing.T, svc *svcseal.Responses) svcseal.Response {
	t.Helper()
	return e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("conditional_award"),
		AwardedOn: new("2026-12-01"), Text: sealing.ResponseText{Notes: new("subject to a bond")}})
}

func TestOcCorrectionOfAnEarlierAwardLeavesTheRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e).WithConditions(condRegister(t))
	earlier := e.conditional(t, svc)
	ocWon(t, e, svc, "AED")
	won := ocMustRead(t, e.tender)
	events := len(ocEvents(t, e.tender))
	entries, _ := ocWritten(t, e.tender)

	first := e.correctAward(t, svc, earlier, nil)
	e.correctAward(t, svc, first, nil)

	assert.Equal(t, won, ocMustRead(t, e.tender), "only a correction of the last award updates the record (§7.4.19 step 5)")
	assert.Len(t, ocEvents(t, e.tender), events)
	after, _ := ocWritten(t, e.tender)
	assert.Equal(t, entries, after)
	assert.Equal(t, earlier.ID, *first.SupersedesID, "the correction itself is recorded")
}

func TestOcRepeatedCorrectionsOfTheLastAwardUpdateTheRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e).WithConditions(condRegister(t))
	earlier := e.conditional(t, svc)
	award := ocWon(t, e, svc, "AED")
	e.correctAward(t, svc, earlier, nil)

	first := e.correctAward(t, svc, award, new("2400000.00"))
	assert.Equal(t, "2400000.00", *ocMustRead(t, e.tender).Awarded, "a correction of an earlier award recorded since does not make it the last")
	e.correctAward(t, svc, first, new("2300000.00"))

	assert.Equal(t, "2300000.00", *ocMustRead(t, e.tender).Awarded)
}

// intent records a letter of intent with a value, which moves a Submitted Tender to Won.
func (e *ocEnv) intent(t *testing.T, svc *svcseal.Responses) svcseal.Response {
	t.Helper()
	return e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_intent"),
		AwardedOn: new("2026-12-03"), ContractValue: new("2000000.00"), Currency: new("AED"), ReasonCategory: new("best_value"),
		Competitors: ocCompetitors()})
}

func TestOcLetterOfAwardAfterALetterOfIntentUpdatesTheRecord(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	intent := e.intent(t, svc)
	won := ocMustRead(t, e.tender)

	e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
		AwardedOn: new("2026-12-20"), ContractValue: new("2500000.50"), Currency: new("USD"), ReasonCategory: new("technical_score"),
		Competitors: []sealing.Competitor{{Name: "Gamma Co", Rank: new(2)}}})

	row := ocMustRead(t, e.tender)
	assert.Equal(t, won.ID, row.ID)
	assert.Equal(t, "won", row.FinalState)
	assert.Equal(t, "2500000.50", *row.Awarded)
	assert.Equal(t, "USD", *row.Currency)
	assert.Nil(t, row.Estimated, "the one-currency rule (rule 7)")
	assert.Equal(t, "technical_score", *row.Reason)
	assert.JSONEq(t, `[{"name":"Gamma Co","rank":2}]`, row.Competitors)
	assert.Equal(t, "2026-12-20", row.ClosedOn)
	assert.EqualValues(t, won.Version+1, row.Version)
	assert.Equal(t, 2, ocAssertAnnounced(t, e.tender, row))

	e.correctAward(t, svc, intent, new("1.00"))
	assert.Equal(t, row, ocMustRead(t, e.tender), "the record rests on the letter of award, not the letter of intent (rule 6)")
}

func TestOcLetterOfAwardWithoutAValueKeepsWhatTheRecordHolds(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	e.intent(t, svc)
	won := ocMustRead(t, e.tender)

	e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
		AwardedOn: new("2026-12-20")})

	row := ocMustRead(t, e.tender)
	assert.Equal(t, won.Awarded, row.Awarded)
	assert.Equal(t, won.Currency, row.Currency)
	assert.Equal(t, won.Estimated, row.Estimated)
	assert.Equal(t, won.Reason, row.Reason)
	assert.JSONEq(t, ocCompetitorsJSON, row.Competitors)
	assert.Equal(t, "2026-12-20", row.ClosedOn)
	assert.Equal(t, 2, ocAssertAnnounced(t, e.tender, row))
}

func TestOcConditionalAwardOfAWonTenderIsNeverTheRecordsAward(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e).WithConditions(condRegister(t))
	award := ocWon(t, e, svc, "AED")
	won := ocMustRead(t, e.tender)

	conditional := e.conditional(t, svc)
	assert.Equal(t, won, ocMustRead(t, e.tender))
	e.correctAward(t, svc, award, new("2400000.00"))
	row := ocMustRead(t, e.tender)
	assert.Equal(t, "2400000.00", *row.Awarded, "a conditional award recorded since does not replace the letter of award")
	e.correctAward(t, svc, conditional, new("1.00"))
	assert.Equal(t, row, ocMustRead(t, e.tender))
}

func TestOcCorrectedAwardWithoutAValueKeepsTheLetterOfIntentsValue(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	e.intent(t, svc)
	award := e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
		AwardedOn: new("2026-12-20")})

	e.correctAward(t, svc, award, nil)

	row := ocMustRead(t, e.tender)
	require.NotNil(t, row.Awarded, "a value the letter of award does not state comes from the letter of intent (rule 6)")
	assert.Equal(t, "2000000.00", *row.Awarded)
	assert.Equal(t, "best_value", *row.Reason)
	assert.JSONEq(t, ocCompetitorsJSON, row.Competitors)
	assert.Equal(t, "2026-12-08", row.ClosedOn, "the close date comes from the first award")
}

func TestOcLetterOfAwardCorrectedIntoAConditionalAwardFallsBackToTheNextAward(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e).WithConditions(condRegister(t))
	e.intent(t, svc)
	award := e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
		AwardedOn: new("2026-12-20"), ContractValue: new("2500000.50"), Currency: new("USD"), ReasonCategory: new("technical_score")})

	_, _, err := svc.Correct(e.ctx, e.id, ocKey(), e.tender, award.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{
		Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("conditional_award"), AwardedOn: new("2026-12-20"),
		ContractValue: new("2500000.50"), Currency: new("USD"), ReceivedAt: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "2000000.00", *row.Awarded, "a conditional award is never the record's award (rule 6)")
	assert.Equal(t, "AED", *row.Currency)
	assert.Equal(t, "100000.00", *row.Estimated)
	assert.Equal(t, "best_value", *row.Reason)
	assert.Equal(t, "2026-12-03", row.ClosedOn)
	assert.Equal(t, 3, ocAssertAnnounced(t, e.tender, row))
}

func TestOcCorrectionThatChangesNoFactWritesNothing(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	award := ocWon(t, e, svc, "AED")
	won := ocMustRead(t, e.tender)

	_, _, err := svc.Correct(e.ctx, e.id, ocKey(), e.tender, award.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{
		Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"), AwardedOn: new("2026-12-03"),
		ContractValue: new("2500000.50"), Currency: new("AED"), ReasonCategory: new("best_value"), Competitors: ocCompetitors(),
		ReceivedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}})
	require.NoError(t, err)

	assert.Equal(t, won, ocMustRead(t, e.tender))
	assert.Equal(t, 1, ocAssertAnnounced(t, e.tender, won), "no fact changed, so no OutcomeWritten (rule 11)")
}

func TestOcSupersedingAwardOfALostTenderKeepsTheMoveDate(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	lost := e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(false), AwardedOn: new("2026-12-03"),
		ReasonCategory: new("price")})
	before := ocMustRead(t, e.tender)

	_, _, err := svc.Correct(e.ctx, e.id, ocKey(), e.tender, lost.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{
		Kind: sealing.ResponseAward, Favourable: new(false), AwardedOn: new("2026-12-04"), ReasonCategory: new("schedule"),
		Competitors: ocCompetitors(), ReceivedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}})
	require.NoError(t, err)

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "lost", row.FinalState)
	assert.Equal(t, before.ClosedOn, row.ClosedOn, "a closed state keeps the date of its move (rule 4)")
	assert.Equal(t, "schedule", *row.Reason)
	assert.JSONEq(t, ocCompetitorsJSON, row.Competitors)
	assert.Equal(t, "100000.00", *row.Estimated)
	ocAssertAnnounced(t, e.tender, row)
}

func TestOcSupersedingAwardWithoutARecordWritesNothing(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	ocBidCost(t, e)
	svc := ocResponses(t, e)
	conditional := e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_intent"),
		AwardedOn: new("2026-12-03"), ContractValue: new("10.00"), Currency: new("AED")})
	_, err := admin(t).Exec(context.Background(), `DELETE FROM tender_outcome WHERE tender_id = $1`, e.tender)
	require.NoError(t, err)
	_, _, err = svc.Correct(e.ctx, e.id, ocKey(), e.tender, conditional.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{
		Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_intent"), AwardedOn: new("2026-12-03"),
		ContractValue: new("11.00"), Currency: new("AED"), ReceivedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}})
	require.NoError(t, err)

	_, ok := ocRead(t, e.tender)
	assert.False(t, ok, "a Tender with no record gets none from a correction")
	assert.Len(t, ocEvents(t, e.tender), 1, "only the event of the first write")
}

func TestOcRestrictionMarksTheRecordWithTheRestrictionsSequence(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{Store: pgcomm.NewStore(pool), Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox()})
	env := newRestrictionEnv(t, outcomes)
	outcome := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on)
		VALUES ($1, $2, $3, 1, 'lost', '2026-11-01')`, outcome, env.tenant, env.tender)
	require.NoError(t, err)

	_, _, err = env.restrict("oc-restrict")
	require.NoError(t, err)

	row := ocMustRead(t, env.tender)
	assert.True(t, row.Restricted)
	assert.EqualValues(t, 2, row.Version)
	var restrictionSeq int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT seq FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`,
		env.tender).Scan(&restrictionSeq))
	assert.Equal(t, restrictionSeq, row.ChainSeq, "the record keeps the sequence of the restriction's entry")
	events := ocEvents(t, env.tender)
	require.Len(t, events, 1, "the record is announced again")
	assert.Equal(t, true, events[0]["restricted"])
	assert.EqualValues(t, restrictionSeq, events[0]["chain_seq"])
	assert.EqualValues(t, 2, events[0]["record_version"])
	assert.Equal(t, outcome.String(), events[0]["outcome_id"])
	seqs, _ := ocWritten(t, env.tender)
	assert.Empty(t, seqs, "a restriction appends no OutcomeWritten")
}

func TestOcRestrictionOfATenderWithoutARecordWritesNothing(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{Store: pgcomm.NewStore(pool), Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox()})
	env := newRestrictionEnv(t, outcomes)

	_, _, err := env.restrict("oc-restrict-none")
	require.NoError(t, err)

	_, ok := ocRead(t, env.tender)
	assert.False(t, ok)
	assert.Empty(t, ocEvents(t, env.tender))
}

func TestOcContractedTenderKeepsItsRequestedSecuritiesAndWritesNoCancellation(t *testing.T) {
	e := newOcEnv(t, "active", "submitted", "won")
	requested := fxSecurity(t, e.tenant, e.tender, "performance_bond", "requested", "")

	_, _, err := e.tenders.RecordContractExecution(e.ctx, e.id, ocKey(), e.tender, svclc.ContractExecution{ExecutedOn: "2026-12-10"})
	require.NoError(t, err)

	assert.Equal(t, "requested", fxRead(t, requested).Status)
	assert.Zero(t, ocCancelled(t, e.tender))
}

// ocAPI is the real router with the outcome route mounted. The route is of release phase 2, and the shared harness
// mounts the deployed phase only.
func ocAPI(t *testing.T, e *ocEnv) *httpAPI {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, RequestDeadline: time.Minute, FreshAuthMaxAge: time.Hour,
		Now: func() time.Time { return harnessClock }, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: commercialhttp.Routes(commercialhttp.Services{Outcomes: e.outcomes}),
	})
	require.NoError(t, err)
	return &httpAPI{t: t, router: router}
}

func TestOcOutcomeRoute(t *testing.T) {
	e := newOcEnv(t, "active")
	api := ocAPI(t, e)
	path := "/api/v1/tenders/" + e.tender.String() + "/outcome"
	api.do(e.id, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "OUTCOME_NOT_FOUND")
	api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/outcome", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	api.do(e.id, http.MethodGet, "/api/v1/tenders/x/outcome", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	_, _, err := e.tenders.CounterpartyWithdrawal(e.ctx, e.id, ocKey(), e.tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.NoError(t, err)
	row := ocMustRead(t, e.tender)

	got := api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, row.ID.String(), got["id"])
	assert.Equal(t, e.tender.String(), got["tender_id"])
	assert.Equal(t, "withdrawn", got["final_state"])
	assert.Equal(t, "counterparty", got["withdrawn_by"])
	assert.NotContains(t, got, "bid_cost_by_category", "the Tender held no category amount")
	assert.Equal(t, row.ClosedOn, got["closed_on"])
	assert.Equal(t, e.client.String(), got["client_id"])
	assert.Equal(t, "100000.00", got["estimated_value"])
	assert.Equal(t, "AED", got["currency"])
	assert.Equal(t, "5000.25", got["bid_cost_amount"])
	assert.Equal(t, "AED", got["bid_cost_currency"])
	assert.EqualValues(t, 40.5, got["bid_cost_hours"])
	for name, set := range map[string]string{"a withdrawn record with no party": "NULL", "an unknown party": "'neither'"} {
		_, err = admin(t).Exec(context.Background(), `UPDATE tender_outcome SET withdrawn_by = `+set+` WHERE tender_id = $1`, e.tender)
		assert.ErrorContains(t, err, "tender_outcome_withdrawn_by_check", name)
	}
	assert.Equal(t, []any{}, got["competitors"])
	assert.EqualValues(t, 1, got["record_version"])
	for _, unset := range []string{"reason_category", "awarded_value", "submitted_at"} {
		assert.NotContains(t, got, unset, "an unset optional field is omitted")
	}
	assert.NotContains(t, got, "restricted", "the read carries no restricted flag")
	assert.NotContains(t, got, "chain_seq")
}

func TestOcOutcomeRouteOnARestrictedTenderNeedsAViewGrant(t *testing.T) {
	e := newOcEnv(t, "active")
	_, _, err := e.tenders.CounterpartyWithdrawal(e.ctx, e.id, ocKey(), e.tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.NoError(t, err)
	asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
	api := ocAPI(t, e)
	path := "/api/v1/tenders/" + e.tender.String() + "/outcome"

	e.level = access.LevelNone
	api.do(e.id, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.level = access.LevelView
	api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK)
}

func TestOcOutcomeRouteRefusesACallerWithoutStanding(t *testing.T) {
	e := newOcEnv(t, "active")
	_, _, err := e.tenders.CounterpartyWithdrawal(e.ctx, e.id, ocKey(), e.tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.NoError(t, err)
	api := ocAPI(t, e)
	stranger := identity.Identity{TenantID: e.tenant, UserID: uuid.New()}

	api.do(stranger, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/outcome", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	foreign := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	api.do(foreign, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/outcome", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

// stxStore is the Commercial store under the application role, called without a service in front of it.
func stxStore(t *testing.T) *pgcomm.Store { return pgcomm.NewStore(tenantPool(t, postgres.RoleApp)) }

// stxCanceled is a tenant context whose caller has already given up.
func stxCanceled(tenant uuid.UUID) context.Context {
	ctx, cancel := context.WithCancel(asTenant(tenant))
	cancel()
	return ctx
}

const stxNotANumber, stxNotADate = "not-a-number", "31/12/2026"

func stxAssertNotANumber(t *testing.T, err error) {
	t.Helper()
	assert.ErrorContains(t, err, stxNotANumber)
}

func stxAssertNotADate(t *testing.T, err error) {
	t.Helper()
	var parse *time.ParseError
	assert.ErrorAs(t, err, &parse)
}

func TestOutcomeStoreRefusesAValueThePostgresTypesCannotHold(t *testing.T) {
	store := stxStore(t)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	bad := stxNotANumber
	insert := func(mutate func(*commercial.Outcome)) error {
		o := commercial.Outcome{ID: uuid.New(), TenantID: tenant, TenderID: uuid.New(), FinalState: "lost", ClosedOn: "2026-12-01"}
		mutate(&o)
		return store.InsertOutcome(ctx, o)
	}

	stxAssertNotADate(t, insert(func(o *commercial.Outcome) { o.ClosedOn = stxNotADate }))
	stxAssertNotANumber(t, insert(func(o *commercial.Outcome) { o.EstimatedValue = &bad }))
	stxAssertNotANumber(t, insert(func(o *commercial.Outcome) { o.AwardedValue = &bad }))
	stxAssertNotANumber(t, insert(func(o *commercial.Outcome) { o.BidCostHours = &bad }))
	stxAssertNotANumber(t, insert(func(o *commercial.Outcome) { o.BidCostAmount = &bad }))

	badDate := stxNotADate
	stxAssertNotADate(t, store.UpdateOutcomeState(ctx, tenant, uuid.New(), "lost", nil, &badDate, 1))
	stxAssertNotANumber(t, store.UpdateOutcomeAward(ctx, tenant, uuid.New(), commercial.OutcomeAward{AwardedValue: &bad}, 1))
	stxAssertNotANumber(t, store.UpdateOutcomeAward(ctx, tenant, uuid.New(), commercial.OutcomeAward{EstimatedValue: &bad}, 1))
	stxAssertNotADate(t, store.UpdateOutcomeAward(ctx, tenant, uuid.New(), commercial.OutcomeAward{ClosedOn: &badDate}, 1))
}

func TestOutcomeStoreFirstOfferReadReportsADatabaseFailure(t *testing.T) {
	tenant := uuid.New()

	sent, err := stxStore(t).FirstMainOfferSentAt(stxCanceled(tenant), tenant, uuid.New())

	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, sent)
}
