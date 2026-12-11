//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type approaching struct {
	Kind       string    `json:"deadline_kind"`
	DueAt      time.Time `json:"due_at"`
	WarnDays   *int      `json:"warn_days"`
	Repeat     *int      `json:"repeat_number"`
	Basis      string    `json:"proposal_basis"`
	TenderID   string    `json:"tender_id"`
	OccurredAt time.Time `json:"occurred_at"`
}

// approachingEvents reads the TenderDeadlineApproaching payloads of one Tender's outbox rows, oldest first.
func approachingEvents(t *testing.T, db *pgx.Conn, tender uuid.UUID) []approaching {
	t.Helper()
	rows, err := db.Query(context.Background(),
		`SELECT payload::jsonb -> 'data' FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDeadlineApproaching'
		 ORDER BY ordering_seq`, tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []approaching
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var w approaching
		require.NoError(t, json.Unmarshal(raw, &w))
		out = append(out, w)
	}
	require.NoError(t, rows.Err())
	return out
}

// tenderPaths are the legal moves from Received to each state the jobs' tests seed.
var tenderPaths = map[string][]string{
	"assessing": {"assessing"},
	"active":    {"assessing", "active"},
	"submitted": {"assessing", "active", "submitted"},
	"won":       {"assessing", "active", "submitted", "won"},
	"on_hold":   {"assessing", "active", "on_hold"},
}

// seedTender inserts a Tender and walks it to state through legal moves. Its dates are database expressions
// relative to now(), so no test depends on the host clock.
func seedTender(t *testing.T, db *pgx.Conn, tenant uuid.UUID, state string, dates map[string]string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := db.Exec(context.Background(),
		`INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
	require.NoError(t, err)
	for _, step := range tenderPaths[state] {
		_, err := db.Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, step)
		require.NoError(t, err)
	}
	for col, expr := range dates {
		_, err := db.Exec(context.Background(), fmt.Sprintf(`UPDATE tender SET %s = %s WHERE id = $1`, col, expr), id)
		require.NoError(t, err)
	}
	return id
}

type lagRecorder struct{ lags []time.Duration }

func (l *lagRecorder) DeadlineWarningLag(_ string, d time.Duration) { l.lags = append(l.lags, d) }

func TestDeadlineJob(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant, custom := uuid.New(), uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, deadline_warning_days) VALUES ($1, '{2}')`, custom)
	require.NoError(t, err)

	// A warning is due five minutes before each pass, inside its ten-minute window.
	active := seedTender(t, db, tenant, "active", map[string]string{
		"submission_deadline":    "now() + interval '3 days' - interval '5 minutes'",
		"clarification_deadline": "now() + interval '1 day' - interval '5 minutes'",
	})
	submitted := seedTender(t, db, tenant, "submitted", map[string]string{"offer_valid_until": "now() + interval '7 days' - interval '5 minutes'"})
	held := seedTender(t, db, tenant, "on_hold", map[string]string{"submission_deadline": "now() + interval '3 days' - interval '5 minutes'"})
	passed := seedTender(t, db, tenant, "active", map[string]string{"submission_deadline": "now() - interval '1 hour'"})
	notYet := seedTender(t, db, tenant, "active", map[string]string{"submission_deadline": "now() + interval '3 days' + interval '2 hours'"})
	assessing := seedTender(t, db, custom, "assessing", map[string]string{"submission_deadline": "now() + interval '2 days' - interval '5 minutes'"})
	notAnOffset := seedTender(t, db, custom, "assessing", map[string]string{"submission_deadline": "now() + interval '3 days' - interval '5 minutes'"})

	pool := tenantPool(t, postgres.RoleLoop)
	m := &lagRecorder{}
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 100).
		WithClock(func() time.Time { return dbNow(t) }).WithMetrics(m)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)

	warnings := func(id uuid.UUID) map[string]int {
		out := map[string]int{}
		for _, w := range approachingEvents(t, db, id) {
			require.NotNil(t, w.WarnDays, "a warning carries warn_days")
			assert.Nil(t, w.Repeat, "a warning carries no repeat number")
			out[w.Kind] = *w.WarnDays
		}
		return out
	}
	assert.Equal(t, map[string]int{"submission_deadline": 3, "clarification_deadline": 1}, warnings(active), "default offsets 7, 3 and 1")
	assert.Equal(t, map[string]int{"offer_validity": 7}, warnings(submitted), "a Submitted Tender warns of its offer validity end")
	assert.Equal(t, map[string]int{"submission_deadline": 3}, warnings(held), "a Tender on hold keeps the dates of the state it left")
	assert.Empty(t, warnings(passed), "a date that has passed raises no warning")
	assert.Empty(t, warnings(notYet), "a warning not yet due waits")
	assert.Equal(t, map[string]int{"submission_deadline": 2}, warnings(assessing), "the tenant's own offset")
	assert.Empty(t, warnings(notAnOffset), "three days is not one of the tenant's offsets")

	published := len(m.lags)
	assert.GreaterOrEqual(t, published, 4, "one lag observation per warning published, and other tenants' due warnings too")
	for _, lag := range m.lags {
		assert.Positive(t, lag)
		assert.Less(t, lag, time.Duration(10)*time.Minute, "within the pass window")
	}

	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, active), 2, "a repeat pass publishes nothing new")
	assert.Len(t, m.lags, published, "a repeat observes no lag")

	// A moved date carries a new envelope id, so it warns again at the new date.
	_, err = db.Exec(ctx, `UPDATE tender SET submission_deadline = submission_deadline + interval '1 minute' WHERE id = $1`, active)
	require.NoError(t, err)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, active), 3)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, active), 3)
}

// errorLog keeps the fields of each error line, so a test can name the item a job logged a failure for.
type errorLog struct {
	nopLog
	mu     sync.Mutex
	errors []map[string]any
}

func (l *errorLog) Error(_ string, fields map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fields)
}

// loggedFor lists the errors the log holds for one Tender.
func (l *errorLog) loggedFor(tender uuid.UUID) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, f := range l.errors {
		if f["tender_id"] == tender.String() {
			out = append(out, f)
		}
	}
	return out
}

// faultyDeadlines is the store of the deadline jobs with the faults a test sets: the Tenders whose locked read fails,
// the claim that fails, and a record of each claim's keyset and page.
type faultyDeadlines struct {
	portlc.DeadlineStore
	mu sync.Mutex
	// failTender makes the locked read of these Tenders fail.
	failTender map[uuid.UUID]error
	// failClaim makes the claim of the kind fail from its n-th call on.
	failClaim map[string]claimFault
	claims    map[string][]claimCall
	reads     int
}

type claimFault struct {
	from int
	err  error
}

type claimCall struct {
	after *portlc.TenderKey
	page  []portlc.TenderKey
}

func newFaultyDeadlines(real portlc.DeadlineStore) *faultyDeadlines {
	return &faultyDeadlines{DeadlineStore: real, failTender: map[uuid.UUID]error{}, failClaim: map[string]claimFault{}, claims: map[string][]claimCall{}}
}

// claimed records one claim and answers the fault set for its kind.
func (f *faultyDeadlines) claimed(kind string, after *portlc.TenderKey) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims[kind] = append(f.claims[kind], claimCall{after: after})
	n := len(f.claims[kind])
	if fault, ok := f.failClaim[kind]; ok && n >= fault.from {
		return n, fault.err
	}
	return n, nil
}

func (f *faultyDeadlines) answered(kind string, n int, page []portlc.TenderKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims[kind][n-1].page = page
}

func (f *faultyDeadlines) ClaimDateWarnings(ctx context.Context, since, until time.Time, after *portlc.TenderKey, limit int) ([]portlc.DateWarning, error) {
	n, err := f.claimed("warnings", after)
	if err != nil {
		return nil, err
	}
	rows, err := f.DeadlineStore.ClaimDateWarnings(ctx, since, until, after, limit)
	keys := make([]portlc.TenderKey, len(rows))
	for i, r := range rows {
		keys[i] = r.TenderKey
	}
	f.answered("warnings", n, keys)
	return rows, err
}

func (f *faultyDeadlines) ClaimLapseCandidates(ctx context.Context, since, until time.Time, period time.Duration, after *portlc.TenderKey, limit int) ([]portlc.TenderKey, error) {
	n, err := f.claimed("lapses", after)
	if err != nil {
		return nil, err
	}
	rows, err := f.DeadlineStore.ClaimLapseCandidates(ctx, since, until, period, after, limit)
	f.answered("lapses", n, rows)
	return rows, err
}

func (f *faultyDeadlines) ClaimWonReviews(ctx context.Context, since, until time.Time, after *portlc.TenderKey, limit int) ([]portlc.WonReview, error) {
	n, err := f.claimed("reviews", after)
	if err != nil {
		return nil, err
	}
	rows, err := f.DeadlineStore.ClaimWonReviews(ctx, since, until, after, limit)
	keys := make([]portlc.TenderKey, len(rows))
	for i, r := range rows {
		keys[i] = r.TenderKey
	}
	f.answered("reviews", n, keys)
	return rows, err
}

func (f *faultyDeadlines) GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	f.mu.Lock()
	f.reads++
	err := f.failTender[id]
	f.mu.Unlock()
	if err != nil {
		return lifecycle.Tender{}, err
	}
	return f.DeadlineStore.GetForUpdate(ctx, tenantID, id)
}

func (f *faultyDeadlines) claimCalls(kind string) []claimCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]claimCall(nil), f.claims[kind]...)
}

var errClaimDown = errors.New("claim function unavailable")
var errTenderRead = errors.New("tender read failed")

// farFrom is a pass time well away from every date other tests seed, so a pass at it claims only the dates a test sets
// relative to it. The warning claim reads no clock of its own.
func farFrom(t *testing.T) time.Time {
	t.Helper()
	return dbNow(t).Add(1000 * 24 * time.Hour)
}

// firstByID splits Tenders of one tenant into the one a claim reads first and the rest, as the database orders ids: by bytes.
func firstByID(ids ...uuid.UUID) (first uuid.UUID, rest []uuid.UUID) {
	sorted := slices.Clone(ids)
	slices.SortFunc(sorted, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return sorted[0], sorted[1:]
}

// dropDatesAtEnd clears the deadline dates of the tenants' Tenders when the test ends, so no later pass of another test
// claims them from the shared database.
func dropDatesAtEnd(t *testing.T, tenants ...uuid.UUID) {
	t.Helper()
	t.Cleanup(func() {
		for _, tenant := range tenants {
			_, err := admin(t).Exec(context.Background(),
				`UPDATE tender SET submission_deadline = NULL, clarification_deadline = NULL, offer_valid_until = NULL WHERE tenant_id = $1`, tenant)
			assert.NoError(t, err)
		}
	})
}

// atSQL writes a time as a database literal.
func atSQL(at time.Time) string {
	return fmt.Sprintf("'%s'::timestamptz", at.UTC().Format(time.RFC3339Nano))
}

// warningsByKind maps each deadline kind a Tender was warned of to its offset.
func warningsByKind(t *testing.T, db *pgx.Conn, tender uuid.UUID) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, w := range approachingEvents(t, db, tender) {
		require.NotNil(t, w.WarnDays)
		out[w.Kind] = *w.WarnDays
	}
	return out
}

// seedHeldTender walks a Tender to the state it is held from, sets its dates, then places it On hold.
func seedHeldTender(t *testing.T, db *pgx.Conn, tenant uuid.UUID, from string, dates map[string]string) uuid.UUID {
	t.Helper()
	id := seedTender(t, db, tenant, from, dates)
	_, err := db.Exec(context.Background(), `UPDATE tender SET state = 'on_hold' WHERE id = $1`, id)
	require.NoError(t, err)
	return id
}

func TestDeadlineJobWarnsAHeldTenderForTheDatesOfTheStateItLeft(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	pass := farFrom(t)
	tenant := uuid.New()
	dropDatesAtEnd(t, tenant)
	due3 := atSQL(pass.Add(3*24*time.Hour - 5*time.Minute))
	due7 := atSQL(pass.Add(7*24*time.Hour - 5*time.Minute))
	due1 := atSQL(pass.Add(1*24*time.Hour - 5*time.Minute))

	fromActive := seedHeldTender(t, db, tenant, "active", map[string]string{"submission_deadline": due3, "clarification_deadline": due1, "offer_valid_until": due7})
	fromAssessing := seedHeldTender(t, db, tenant, "assessing", map[string]string{"clarification_deadline": due1})
	fromSubmitted := seedHeldTender(t, db, tenant, "submitted", map[string]string{"submission_deadline": due3, "offer_valid_until": due7})
	fromWon := seedHeldTender(t, db, tenant, "won", map[string]string{"submission_deadline": due3, "offer_valid_until": due7})

	pool := tenantPool(t, postgres.RoleLoop)
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 100).
		WithClock(func() time.Time { return pass })
	_, err := job.RunOnce(ctx)
	require.NoError(t, err)

	assert.Equal(t, map[string]int{"submission_deadline": 3, "clarification_deadline": 1}, warningsByKind(t, db, fromActive), "a Tender held from Active warns of its two dates, not of offer validity")
	assert.Equal(t, map[string]int{"clarification_deadline": 1}, warningsByKind(t, db, fromAssessing))
	assert.Equal(t, map[string]int{"offer_validity": 7}, warningsByKind(t, db, fromSubmitted), "a Tender held from Submitted warns of offer validity only")
	assert.Empty(t, warningsByKind(t, db, fromWon), "a Won Tender holds no warning date")

	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, fromActive), 2, "a repeat pass publishes nothing new")
}

func TestDeadlineJobWarnsAHeldTenderWithAnEmptyRecipientsList(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	pass := farFrom(t)
	tenant := uuid.New()
	dropDatesAtEnd(t, tenant)
	held := seedHeldTender(t, db, tenant, "active", map[string]string{"submission_deadline": atSQL(pass.Add(3*24*time.Hour - 5*time.Minute))})

	pool := tenantPool(t, postgres.RoleLoop)
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 100).
		WithClock(func() time.Time { return pass })
	_, err := job.RunOnce(ctx)
	require.NoError(t, err)

	var kind string
	var recipients int
	require.NoError(t, db.QueryRow(ctx,
		`SELECT payload::jsonb -> 'data' ->> 'deadline_kind', jsonb_array_length(payload::jsonb -> 'data' -> 'recipients')
		 FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDeadlineApproaching'`, held.String()).Scan(&kind, &recipients))
	assert.Equal(t, "submission_deadline", kind)
	assert.Zero(t, recipients, "Notification addresses an empty list to the Tender Admins only")
}

func TestDeadlineJobRaisesNoWarningForATerminalTender(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	pass := farFrom(t)
	tenant := uuid.New()
	dropDatesAtEnd(t, tenant)
	due3 := atSQL(pass.Add(3*24*time.Hour - 5*time.Minute))
	dates := map[string]string{"submission_deadline": due3, "clarification_deadline": due3, "offer_valid_until": due3}

	cases := []struct{ name, from, to string }{
		{"withdrawn", "active", "withdrawn"},
		{"lapsed", "active", "lapsed"},
		{"lost", "submitted", "lost"},
		{"declined", "assessing", "declined"},
	}
	ids := map[string]uuid.UUID{}
	for _, c := range cases {
		id := seedTender(t, db, tenant, c.from, dates)
		_, err := db.Exec(ctx, `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, c.to)
		require.NoError(t, err)
		ids[c.name] = id
	}
	live := seedTender(t, db, tenant, "active", map[string]string{"submission_deadline": due3})

	pool := tenantPool(t, postgres.RoleLoop)
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 100).
		WithClock(func() time.Time { return pass })
	_, err := job.RunOnce(ctx)
	require.NoError(t, err)

	assert.Equal(t, map[string]int{"submission_deadline": 3}, warningsByKind(t, db, live), "the live Tender of the same tenant is warned")
	for name, id := range ids {
		assert.Empty(t, approachingEvents(t, db, id), "a %s Tender raises no warning", name)
	}
}

func TestHoldMovesNoDeadline(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tctx := asTenant(id.TenantID)
	d, _, err := svc.Create(tctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	_, _, err = svc.Accept(tctx, id, &write.Key{Value: "accept", Fingerprint: "a"}, d.ID, nil)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE tender SET submission_deadline = now() + interval '10 days',
		clarification_deadline = now() + interval '5 days', offer_valid_until = now() + interval '40 days' WHERE id = $1`, d.ID)
	require.NoError(t, err)

	type dates struct{ submission, clarification, validity time.Time }
	read := func() dates {
		var r dates
		require.NoError(t, db.QueryRow(ctx,
			`SELECT submission_deadline, clarification_deadline, offer_valid_until FROM tender WHERE id = $1`, d.ID).
			Scan(&r.submission, &r.clarification, &r.validity))
		return r
	}
	before := read()

	held, _, err := svc.Hold(tctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, d.ID, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	require.Equal(t, lifecycle.StateOnHold, held.State)
	assert.Equal(t, before, read(), "placing a Tender On hold moves no date")

	_, _, err = svc.Resume(tctx, id, &write.Key{Value: "resume", Fingerprint: "r"}, d.ID, "client confirmed")
	require.NoError(t, err)
	assert.Equal(t, before, read(), "resuming moves no date either")
}

func TestDeadlineJobLeavesATenderWhoseWarningFailsAndWarnsTheOthers(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	pass := farFrom(t)
	tenant := uuid.New()
	dropDatesAtEnd(t, tenant)
	// Each Tender has its 3-day warning due five minutes before the pass.
	due := map[string]string{"submission_deadline": atSQL(pass.Add(3*24*time.Hour - 5*time.Minute))}
	// The claim reads a tenant's Tenders by id, so the failing one is the first of the three and the others come after it.
	failing, rest := firstByID(seedTender(t, db, tenant, "active", due), seedTender(t, db, tenant, "active", due), seedTender(t, db, tenant, "active", due))
	before, after := rest[0], rest[1]

	pool := tenantPool(t, postgres.RoleLoop)
	store := newFaultyDeadlines(pglc.NewStore(pool))
	store.failTender[failing] = errTenderRead
	log := &errorLog{}
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), store, postgres.NewOutbox(), log, 100).WithClock(func() time.Time { return pass })

	n, err := job.RunOnce(ctx)
	require.Error(t, err, "the run reports the Tender it left")
	assert.ErrorContains(t, err, "1 Tenders left for the next run")
	assert.Equal(t, 2, n, "the other two Tenders are warned")
	assert.Len(t, approachingEvents(t, db, before), 1)
	assert.Len(t, approachingEvents(t, db, after), 1)
	assert.Empty(t, approachingEvents(t, db, failing), "the failed Tender has no warning")
	logged := log.loggedFor(failing)
	require.Len(t, logged, 1, "the failure is logged with its Tender")
	assert.Contains(t, logged[0]["error"], errTenderRead.Error())
	assert.Empty(t, log.loggedFor(before))

	delete(store.failTender, failing)
	n, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the next pass warns the Tender it left, and only that one")
	assert.Len(t, approachingEvents(t, db, failing), 1)
	assert.Len(t, approachingEvents(t, db, before), 1)
}

func TestDeadlineJobPagesByTenderFromTheLastTenantAndTender(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	pass := farFrom(t)
	// Two tenants of two Tenders each; the first Tender of the first tenant has two warnings due, which stay on one page.
	first, second := uuid.New(), uuid.New()
	dropDatesAtEnd(t, first, second)
	three := map[string]string{"submission_deadline": atSQL(pass.Add(3*24*time.Hour - 5*time.Minute))}
	both := map[string]string{
		"submission_deadline":    three["submission_deadline"],
		"clarification_deadline": atSQL(pass.Add(24*time.Hour - 5*time.Minute)),
	}
	tenders := []uuid.UUID{
		seedTender(t, db, first, "active", both), seedTender(t, db, first, "active", three),
		seedTender(t, db, second, "active", three), seedTender(t, db, second, "active", three),
	}

	pool := tenantPool(t, postgres.RoleLoop)
	store := newFaultyDeadlines(pglc.NewStore(pool))
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), store, postgres.NewOutbox(), nopLog{}, 2).WithClock(func() time.Time { return pass })

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5, n, "five warnings: two on the first Tender and one on each other")

	calls := store.claimCalls("warnings")
	require.Len(t, calls, 3, "two full pages of two Tenders, then an empty one that ends the run")
	assert.Nil(t, calls[0].after, "the first page has no keyset")
	for i := 1; i < len(calls); i++ {
		prev := calls[i-1].page
		require.NotEmpty(t, prev)
		require.NotNil(t, calls[i].after)
		assert.Equal(t, prev[len(prev)-1], *calls[i].after, "page %d continues from the last tenant and Tender of page %d", i+1, i)
	}
	assert.Empty(t, calls[2].page)
	for _, id := range tenders {
		want := 1
		if id == tenders[0] {
			want = 2
		}
		assert.Len(t, approachingEvents(t, db, id), want, "each warning is published once, with none lost between pages")
	}
}

func TestDeadlineJobEndsTheRunWhenAClaimFails(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	pass := farFrom(t)
	tenant := uuid.New()
	dropDatesAtEnd(t, tenant)
	due := map[string]string{"submission_deadline": atSQL(pass.Add(3*24*time.Hour - 5*time.Minute))}
	tenders := []uuid.UUID{seedTender(t, db, tenant, "active", due), seedTender(t, db, tenant, "active", due)}

	cases := []struct {
		name string
		// failFrom is the claim call that fails; published is what the run answers.
		failFrom  int
		published int
		calls     int
	}{
		{"the first claim fails", 1, 0, 1},
		{"a later claim fails after a page was published", 2, 1, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := tenantPool(t, postgres.RoleLoop)
			store := newFaultyDeadlines(pglc.NewStore(pool))
			store.failClaim["warnings"] = claimFault{from: tc.failFrom, err: errClaimDown}
			// A page of one Tender, so the second claim is the one the run would make next.
			job := svclc.NewDeadlines(postgres.NewTransactor(pool), store, postgres.NewOutbox(), nopLog{}, 1).WithClock(func() time.Time { return pass })

			n, err := job.RunOnce(ctx)
			assert.ErrorIs(t, err, errClaimDown, "the claim's error is the run's")
			assert.Equal(t, tc.published, n)
			assert.Len(t, store.claimCalls("warnings"), tc.calls, "a failed claim ends the run: no later claim")
			assert.Equal(t, tc.published, store.reads, "no Tender is read after the failed claim")
		})
	}
	published := 0
	for _, id := range tenders {
		published += len(approachingEvents(t, db, id))
	}
	assert.Equal(t, 1, published, "the one page published before the claim failed warned its Tender once and the other waits")
}

const wrdClaimSQL = `SELECT tender_id, won_review_days FROM claim_won_review_candidates(
	now() - interval '49 hours', now(), NULL, NULL, 100000) WHERE tenant_id = $1`

func wrdClaims(t *testing.T, tenant uuid.UUID) map[uuid.UUID]int {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), wrdClaimSQL, tenant)
	require.NoError(t, err)
	defer rows.Close()
	out := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var days int
		require.NoError(t, rows.Scan(&id, &days))
		out[id] = days
	}
	require.NoError(t, rows.Err())
	return out
}

func TestWonReviewUsesThirtyDaysForATenantWithNoSettingsRow(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	due := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '30 days' - interval '1 hour'"})
	notDue := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '29 days'"})
	got := wrdClaims(t, tenant)
	assert.Equal(t, map[uuid.UUID]int{due: 30}, got, "only the Tender past 30 days is claimed, and with 30 days")
	assert.NotContains(t, got, notDue)
}

func TestWonReviewUsesTheTenantsOwnPeriodNotThirty(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	_, err := db.Exec(context.Background(),
		`INSERT INTO tenant_settings (tenant_id, won_review_days) VALUES ($1, 45)`, tenant)
	require.NoError(t, err)
	atFortyFive := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '45 days' - interval '1 hour'"})
	atThirty := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '30 days' - interval '1 hour'"})
	got := wrdClaims(t, tenant)
	assert.Equal(t, map[uuid.UUID]int{atFortyFive: 45}, got)
	assert.NotContains(t, got, atThirty, "30 days no longer ends the review")
}
