//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// sdlGrants is the Tender ACL Service's grant list: the holders each Tender has, and none for any other.
type sdlGrants map[uuid.UUID][]uuid.UUID

func (g sdlGrants) SystemGrants(_ context.Context, _, tenderID uuid.UUID, _, _ int) ([]lifecycle.AccessGrant, bool, error) {
	var out []lifecycle.AccessGrant
	for _, u := range g[tenderID] {
		out = append(out, lifecycle.AccessGrant{UserID: u, Level: access.LevelView})
	}
	return out, false, nil
}

// sdlLog keeps the failures of the run for the test's own tenant; the claims run across tenants, so a run also meets the
// securities other tests left.
type sdlLog struct {
	nopLog
	tenant string
	failed []string
}

func (l *sdlLog) Error(_ string, f map[string]any) {
	if id, ok := f["security_id"].(string); ok && f["tenant_id"] == l.tenant {
		l.failed = append(l.failed, id)
	}
}

// sdlEnv is the deadline job over the loop role. Its clock is fixed just after midnight, so the warning window
// (23:55 to 00:05) holds the midnight a validity end minus a whole number of days falls on.
type sdlEnv struct {
	job            *svccomm.SecurityDeadlines
	log            *sdlLog
	grants         sdlGrants
	tenant, tender uuid.UUID
	dept           uuid.UUID
	now            time.Time
}

func newSdlEnv(t *testing.T) *sdlEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleLoop)
	e := &sdlEnv{
		log: &sdlLog{tenant: tenant.String()}, grants: sdlGrants{}, tenant: tenant, tender: tender, dept: uuid.New(),
		now: time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC),
	}
	store := pgcomm.NewStore(pool)
	e.job = svccomm.NewSecurityDeadlines(svccomm.SecurityDeadlineDeps{
		Tx: postgres.NewTransactor(pool), Store: store, Deadlines: store,
		Tenders:  svclc.NewLockGate(pglc.NewStore(pool)).WithGrantList(e.grants),
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Log: e.log, Batch: 100, Lease: time.Minute,
	}).WithClock(func() time.Time { return e.now })
	// The Tender's working department is the owner of a Deliverable.
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'bond_pack', 'Bond pack', 'v1', 'not_generatable', $5)`,
		uuid.New(), tenant, tender, stage, e.dept)
	require.NoError(t, err)
	// The expiry claim takes a batch across tenants, so the securities earlier tests left past their validity end are
	// leased away from it, with the database's clock.
	_, err = admin(t).Exec(context.Background(), `UPDATE security_record SET job_lease_until = now() + interval '1 hour'
		WHERE tender_id <> $1 AND job_lease_until IS NULL`, tender)
	require.NoError(t, err)
	return e
}

func (e *sdlEnv) offerValidUntil(t *testing.T, at string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = $2::timestamptz WHERE id = $1`, e.tender, at)
	require.NoError(t, err)
}

func (e *sdlEnv) restrict(t *testing.T, holders ...uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.grants[e.tender] = holders
}

// sdlPath is the moves that reach a status from requested.
var sdlPath = map[string][]string{
	"requested": nil, "received": {"received"}, "submitted": {"received", "submitted"},
	"extension_requested": {"received", "extension_requested"}, "extended": {"received", "extension_requested", "extended"},
	"released": {"received", "released"},
}

// security inserts a record of the Tender in a status, by the moves the trigger allows. An empty validUntil or
// requiredUntil is NULL.
func (e *sdlEnv) security(t *testing.T, kind, status, validUntil, requiredUntil string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO security_record (id, tenant_id, tender_id, kind, required_until)
		VALUES ($1, $2, $3, $4::security_kind, NULLIF($5, '')::date)`, id, e.tenant, e.tender, kind, requiredUntil)
	require.NoError(t, err)
	for _, to := range sdlPath[status] {
		_, err = admin(t).Exec(context.Background(), `UPDATE security_record SET status = $2::security_status,
			valid_until = COALESCE(NULLIF($3, '')::date, valid_until) WHERE id = $1`, id, to, validUntil)
		require.NoError(t, err)
	}
	return id
}

type sdlEvent struct {
	Kind       string
	Subject    string
	WarnDays   *int
	DueAt      time.Time
	Recipients []map[string]any
}

func (e *sdlEnv) events(t *testing.T) []sdlEvent {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload::jsonb -> 'data' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDeadlineApproaching'
		  AND payload::jsonb -> 'data' ->> 'deadline_kind' IN ('security_validity', 'security_coverage_gap')
		ORDER BY payload::jsonb -> 'data' ->> 'deadline_kind', payload::jsonb -> 'data' ->> 'subject_id', payload::jsonb -> 'data' ->> 'due_at'`,
		e.tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []sdlEvent
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var p struct {
			Kind       string           `json:"deadline_kind"`
			Subject    string           `json:"subject_id"`
			WarnDays   *int             `json:"warn_days"`
			DueAt      time.Time        `json:"due_at"`
			Recipients []map[string]any `json:"recipients"`
		}
		require.NoError(t, json.Unmarshal(raw, &p))
		out = append(out, sdlEvent{Kind: p.Kind, Subject: p.Subject, WarnDays: p.WarnDays, DueAt: p.DueAt, Recipients: p.Recipients})
	}
	require.NoError(t, rows.Err())
	return out
}

func (e *sdlEnv) status(t *testing.T, id uuid.UUID) (string, *time.Time) {
	t.Helper()
	var status string
	var lease *time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT status::text, job_lease_until FROM security_record WHERE id = $1`, id).Scan(&status, &lease))
	return status, lease
}

func (e *sdlEnv) moves(t *testing.T) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload || jsonb_build_object('actor_kind', actor_kind::text,
		'actor_sub', coalesce(actor_sub_at_time, '')) FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'SecurityRecordMoved' AND payload ->> 'to_state' = 'expired' ORDER BY seq`, e.tender)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestSecurityValidityWarningGoesToTheWorkingDepartmentsOncePerOffset(t *testing.T) {
	e := newSdlEnv(t)
	due := e.security(t, "performance_bond", "received", "2026-12-17", "")
	e.security(t, "performance_bond", "received", "2026-12-20", "")
	e.security(t, "performance_bond", "requested", "", "")
	e.security(t, "performance_bond", "released", "2026-12-17", "")
	extended := e.security(t, "retention_bond", "extended", "2026-12-17", "")

	_, _ = e.job.WarnValidity(context.Background())

	got := e.events(t)
	require.Len(t, got, 2, "only a live security whose validity end minus an offset falls in the window is warned")
	subjects := []string{got[0].Subject, got[1].Subject}
	assert.ElementsMatch(t, []string{due.String(), extended.String()}, subjects)
	for _, ev := range got {
		assert.Equal(t, "security_validity", ev.Kind)
		require.NotNil(t, ev.WarnDays)
		assert.Equal(t, 3, *ev.WarnDays)
		assert.True(t, time.Date(2026, 12, 17, 23, 59, 59, 0, time.UTC).Equal(ev.DueAt))
		assert.Equal(t, []map[string]any{{"kind": "department", "id": e.dept.String()}}, ev.Recipients)
	}

	_, _ = e.job.WarnValidity(context.Background())
	assert.Len(t, e.events(t), 2, "a second pass over the same window derives the same envelope ids")
	assert.Empty(t, e.log.failed)
}

func TestSecurityValidityWarningOfARestrictedTenderNamesItsGrantHolders(t *testing.T) {
	e := newSdlEnv(t)
	holder := uuid.New()
	e.restrict(t, holder)
	sec := e.security(t, "performance_bond", "submitted", "2026-12-17", "")

	_, _ = e.job.WarnValidity(context.Background())

	got := e.events(t)
	require.Len(t, got, 1)
	assert.Equal(t, sec.String(), got[0].Subject)
	assert.Equal(t, []map[string]any{{"kind": "user", "id": holder.String()}}, got[0].Recipients)
}

func TestSecurityValidityWarningWithNoRecipientIsNotSent(t *testing.T) {
	e := newSdlEnv(t)
	e.restrict(t)
	sec := e.security(t, "performance_bond", "received", "2026-12-17", "")

	_, err := e.job.WarnValidity(context.Background())

	require.Error(t, err, "the run reports the security it left")
	assert.Empty(t, e.events(t), "Notification drops an empty list, so none is sent")
	assert.Contains(t, e.log.failed, sec.String())
}

func TestSecurityCoverageGapWarningGoesOutOncePerDay(t *testing.T) {
	e := newSdlEnv(t)
	e.offerValidUntil(t, "2027-06-30T23:59:59Z")
	short := e.security(t, "bid_bond", "received", "2027-03-01", "")
	e.security(t, "bid_bond", "submitted", "2027-06-30", "")
	late := e.security(t, "performance_bond", "extended", "2027-01-31", "2027-06-30")
	e.security(t, "performance_bond", "received", "2027-06-30", "2027-06-30")
	e.security(t, "advance_payment_guarantee", "received", "2027-03-01", "")
	e.security(t, "bid_bond", "released", "2027-03-01", "")

	_, _ = e.job.WarnCoverageGaps(context.Background())

	got := e.events(t)
	require.Len(t, got, 2, "a bid bond is judged by the offer validity and any other kind by its own required end")
	assert.ElementsMatch(t, []string{short.String(), late.String()}, []string{got[0].Subject, got[1].Subject})
	for _, ev := range got {
		assert.Equal(t, "security_coverage_gap", ev.Kind)
		assert.Nil(t, ev.WarnDays)
		assert.Equal(t, []map[string]any{{"kind": "department", "id": e.dept.String()}}, ev.Recipients)
	}

	_, _ = e.job.WarnCoverageGaps(context.Background())
	assert.Len(t, e.events(t), 2, "a second pass on the same day derives the same envelope ids")

	e.now = e.now.Add(24 * time.Hour)
	_, _ = e.job.WarnCoverageGaps(context.Background())
	assert.Len(t, e.events(t), 4, "the next day announces the gaps again")
	assert.Empty(t, e.log.failed)
}

func TestSecurityCoverageGapOfABidBondIgnoresItsRequiredEnd(t *testing.T) {
	e := newSdlEnv(t)
	e.offerValidUntil(t, "2027-06-30T23:59:59Z")
	bond := e.security(t, "bid_bond", "received", "2027-03-01", "2027-02-01")

	_, _ = e.job.WarnCoverageGaps(context.Background())

	got := e.events(t)
	require.Len(t, got, 1, "a bid bond must cover the offer validity end whatever its required_until (LLD §7.6.3)")
	assert.Equal(t, bond.String(), got[0].Subject)
}

func TestSecurityExpiryMovesAPastSecurityOnceAndClearsItsLease(t *testing.T) {
	e := newSdlEnv(t)
	past := e.security(t, "performance_bond", "received", "2000-01-01", "")
	awaiting := e.security(t, "bid_bond", "extension_requested", "2000-01-01", "")
	future := e.security(t, "performance_bond", "submitted", "2099-06-30", "")
	released := e.security(t, "bid_bond", "released", "2000-01-01", "")

	n, err := e.job.Expire(context.Background())

	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 2)
	for _, id := range []uuid.UUID{past, awaiting} {
		status, lease := e.status(t, id)
		assert.Equal(t, "expired", status)
		assert.Nil(t, lease, "the move clears the claim lease")
	}
	status, _ := e.status(t, future)
	assert.Equal(t, "submitted", status)
	status, _ = e.status(t, released)
	assert.Equal(t, "released", status)

	moves := e.moves(t)
	require.Len(t, moves, 2)
	from := map[string]string{}
	for _, m := range moves {
		assert.Equal(t, "system", m["actor_kind"])
		assert.Equal(t, "tender-service/deadline", m["actor_sub"])
		from[m["security_id"].(string)] = m["from_state"].(string)
	}
	assert.Equal(t, map[string]string{past.String(): "received", awaiting.String(): "extension_requested"}, from)

	_, err = e.job.Expire(context.Background())
	require.NoError(t, err)
	assert.Len(t, e.moves(t), 2, "a security already expired is skipped")
}

func TestSecurityExpirySkipsASecurityAnotherRunHolds(t *testing.T) {
	e := newSdlEnv(t)
	held := e.security(t, "performance_bond", "received", "2000-01-01", "")
	_, err := admin(t).Exec(context.Background(), `UPDATE security_record SET job_lease_until = now() + interval '1 hour' WHERE id = $1`, held)
	require.NoError(t, err)

	_, err = e.job.Expire(context.Background())

	require.NoError(t, err)
	status, lease := e.status(t, held)
	assert.Equal(t, "received", status, "the lease keeps the security from a second run until it lapses")
	assert.NotNil(t, lease)
	assert.Empty(t, e.moves(t))
}

func TestSecurityDeadlineStoreClaimsPageAfterTheKeysetPosition(t *testing.T) {
	store := pgcomm.NewStore(tenantPool(t, postgres.RoleLoop))
	last := uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
	after := &portcomm.SecurityRef{TenantID: last, SecurityID: last}
	now := time.Date(2026, 12, 14, 0, 5, 0, 0, time.UTC)

	warnings, err := store.ClaimWarnings(context.Background(), now.Add(-time.Hour), now, after, 10)
	require.NoError(t, err)
	assert.Empty(t, warnings, "no security sorts after the highest key")
	gaps, err := store.ClaimCoverageGaps(context.Background(), after, 10)
	require.NoError(t, err)
	assert.Empty(t, gaps, "no security sorts after the highest key")
}

func TestSecurityDeadlineStoreExpireRefusesABadDayAndSkipsAnUnknownSecurity(t *testing.T) {
	store := stxStore(t)
	tenant := uuid.New()
	ctx := asTenant(tenant)

	expired, err := store.Expire(ctx, tenant, uuid.New(), stxNotADate)
	stxAssertNotADate(t, err)
	assert.False(t, expired)

	expired, err = store.Expire(ctx, tenant, uuid.New(), "2026-12-14")
	require.NoError(t, err, "a security that is gone or no longer expiring is not an error")
	assert.False(t, expired)
}
