//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// fakeGeneration answers as the generation subsystem; startErr and the others set the next answer.
type fakeGeneration struct {
	startErr, approveErr, cancelErr error
	state                           portauth.RunState
	version                         portauth.SectionVersion
	frames                          string
	starts, approvals, cancels      int
	lastCaller                      portauth.Caller
	startedBy                       map[uuid.UUID]portauth.Caller
}

// startCaller is who started a run for the tenant. The runs job reads the runs of every tenant, so lastCaller can
// belong to a run another test left behind.
func (f *fakeGeneration) startCaller(tenant uuid.UUID) portauth.Caller { return f.startedBy[tenant] }

func (f *fakeGeneration) Draft(context.Context, uuid.UUID, portauth.Caller, portauth.DraftCall) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(f.frames)), nil
}

func (f *fakeGeneration) StartRun(_ context.Context, tenant uuid.UUID, who portauth.Caller, call portauth.RunCall) (portauth.RunStarted, error) {
	f.starts++
	f.lastCaller = who
	if f.startedBy == nil {
		f.startedBy = map[uuid.UUID]portauth.Caller{}
	}
	f.startedBy[tenant] = who
	if f.startErr != nil {
		return portauth.RunStarted{}, f.startErr
	}
	return portauth.RunStarted{GenerationID: "gen-" + call.RunID.String()[:8], ArtefactID: "art-1"}, nil
}

func (f *fakeGeneration) Run(context.Context, uuid.UUID, string) (portauth.RunState, error) {
	return f.state, nil
}

func (f *fakeGeneration) ApproveOutline(_ context.Context, _ uuid.UUID, who portauth.Caller, _ string, _ int, _ string) error {
	f.approvals++
	f.lastCaller = who
	return f.approveErr
}

func (f *fakeGeneration) CancelRun(context.Context, uuid.UUID, portauth.Caller, string, string) error {
	f.cancels++
	return f.cancelErr
}

func (f *fakeGeneration) SectionVersion(context.Context, uuid.UUID, string, string, string) (portauth.SectionVersion, error) {
	return f.version, nil
}

type fixedPrincipal struct {
	id  uuid.UUID
	err error
}

func (p fixedPrincipal) Principal(context.Context, uuid.UUID) (portauth.Principal, error) {
	return portauth.Principal{ID: p.id, Status: "active"}, p.err
}

type automationEnv struct {
	*reviewEnv
	gen       *fakeGeneration
	principal uuid.UUID
}

func newAutomationEnv(t *testing.T, principalErr error) *automationEnv {
	t.Helper()
	e := newReviewEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	gen := &fakeGeneration{}
	principal := uuid.New()
	e.deps = svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"), Grants: e.grants,
		Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts:  svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Generation: gen, Principals: fixedPrincipal{id: principal, err: principalErr}, Entitlements: &fixedEntitlements{state: "active"},
		Limiter: ratelimit.New(nil), GenerationLimit: ratelimit.Limit{PerUser: 10, PerTenant: 120},
	}
	e.svc = svcauth.New(e.deps)
	tenant := e.id.TenantID
	// A run left live would be claimed by the next test that passes the run job over every tenant's rows.
	t.Cleanup(func() { endLiveRuns(tenant) })
	return &automationEnv{reviewEnv: e, gen: gen, principal: principal}
}

// endLiveRuns ends every live run of the tenant as cancelled, on a connection of its own so that it can run in a cleanup.
func endLiveRuns(tenant uuid.UUID) {
	conn, err := pgx.Connect(context.Background(), suite.adminDSN)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close(context.Background()) }()
	_, _ = conn.Exec(context.Background(), `UPDATE automation_run SET ended_at = now(), end_reason = 'cancelled' WHERE tenant_id = $1 AND ended_at IS NULL`, tenant)
}

func (e *automationEnv) start(id identity.Identity, key string) (svcauth.RunView, bool, error) {
	return e.svc.StartRun(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, e.deliverable, svcauth.RunStart{AutoRelease: true})
}

func TestAutomationRunStartCancelAndRefusals(t *testing.T) {
	e := newAutomationEnv(t, nil)
	_, _, err := e.start(e.reviewer, "s0")
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "the holder of the prepare step or a Tender Admin starts (§7.3.17 step 1)")

	v, started, err := e.start(e.preparator, "s1")
	require.NoError(t, err)
	assert.True(t, started)
	assert.Equal(t, authoring.RunStarted, v.State())
	assert.Equal(t, e.principal, v.PrincipalID)
	assert.Equal(t, e.preparator.UserID, e.gen.lastCaller.UserID, "the start carries the starter's own headers (§7.3.17 step 7)")
	again, started, err := e.start(e.preparator, "s1")
	require.NoError(t, err, "the same key replays the run")
	assert.True(t, started)
	assert.Equal(t, v.ID, again.ID)
	assert.Equal(t, 1, e.gen.starts)
	_, _, err = e.start(e.preparator, "s2")
	assert.Equal(t, "AUTOMATION_RUN_LIVE", codeName(t, err), "one live run per Deliverable (§7.3.17 step 2)")

	_, err = e.svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender, v.ID, v.RecordVersion+1)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	cancelled, err := e.svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: "c2", Fingerprint: "c2"}, e.tender, v.ID, v.RecordVersion)
	require.NoError(t, err)
	assert.Equal(t, authoring.RunEnded, cancelled.State())
	assert.Equal(t, authoring.EndCancelled, *cancelled.EndReason)
	assert.Equal(t, 1, e.gen.cancels, "a started run is cancelled at the generation subsystem first (§7.3.19 step 3)")
	_, err = e.svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: "c3", Fingerprint: "c3"}, e.tender, v.ID, cancelled.RecordVersion)
	assert.Equal(t, "AUTOMATION_RUN_ENDED", codeName(t, err))

	e.gen.startErr = errcode.Wrap(errcode.GenerationQuotaExhausted, "", errors.Join(portauth.ErrRefused, errors.New("429")))
	_, _, err = e.start(e.preparator, "s3")
	assert.Equal(t, "GENERATION_QUOTA_EXHAUSTED", codeName(t, err), "a definitive refusal maps as §7.3.16 step 7")
	_, _, err = e.start(e.preparator, "s3")
	assert.Equal(t, "GENERATION_QUOTA_EXHAUSTED", codeName(t, err), "the refusal is the key's answer")
	var reason string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT end_reason FROM automation_run WHERE deliverable_id = $1
		AND end_reason = 'start_failed'`, e.deliverable).Scan(&reason))

	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	pending, started, err := e.start(e.preparator, "s4")
	require.NoError(t, err)
	assert.False(t, started, "no answer leaves the run in Starting with 202 (§7.3.17 step 10)")
	assert.Equal(t, authoring.RunStarting, pending.State())
	assert.Equal(t, 2, count(entryTypes(t, e.tender), "AutomationRunEnded"))
	assert.Equal(t, 3, count(entryTypes(t, e.tender), "AutomationRunStarted"))

	e.gen.startErr = nil
	_, err = admin(t).Exec(context.Background(), `UPDATE automation_run SET created_at = now() - interval '6 minutes' WHERE id = $1`, pending.ID)
	require.NoError(t, err)
	loop := tenantPool(t, postgres.RoleLoop)
	loopStore := pgauth.NewStore(loop)
	job := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: ownRuns{Store: loopStore, tenant: e.id.TenantID}, Reads: loopStore, Tenders: svclc.NewLockGate(pglc.NewStore(loop)),
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: e.cache, Generation: e.gen,
	})
	n, err := job.RunsPass(context.Background(), svcauth.RunsConfig{
		Batch: 10, Lease: time.Minute, Interval: 5 * time.Minute, StartWindow: 10 * time.Minute, QuietBound: 30 * time.Minute,
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1, "the pass counts the runs of every tenant, so this tenant's run is checked by its state below")
	retried, err := e.store.Run(e.ctx, e.id.TenantID, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.RunStarted, retried.State(), "the job repeats the start with the run id as key (§7.3.26 item 3)")
	assert.Equal(t, e.preparator.UserID, e.gen.startCaller(e.id.TenantID).UserID, "with the starter's stored headers")
}

func TestStartRun_QuotaRefusalWithRetryAfter_FirstAnswerAndReplayCarryIt(t *testing.T) {
	e := newAutomationEnv(t, nil)
	refusal := errcode.Wrap(errcode.GenerationQuotaExhausted, "", errors.Join(portauth.ErrRefused, errors.New("429"))).WithRetryAfter(45 * time.Second)
	e.gen.startErr = refusal

	_, _, first := e.start(e.preparator, "quota")
	_, _, replay := e.start(e.preparator, "quota")

	for name, err := range map[string]error{"the first answer": first, "the replay": replay} {
		coded, ok := errcode.As(err)
		require.True(t, ok, name)
		assert.Equal(t, errcode.GenerationQuotaExhausted, coded.Code, name)
		assert.Equal(t, 45*time.Second, coded.RetryAfter, name)
	}
	assert.Equal(t, 1, e.gen.starts, "the replay makes no second call")
}

// authoringRecipientsGeneration records the call a run start makes.
type authoringRecipientsGeneration struct {
	portauth.Generation
	call portauth.RunCall
}

func (g *authoringRecipientsGeneration) StartRun(ctx context.Context, tenant uuid.UUID, who portauth.Caller, call portauth.RunCall) (portauth.RunStarted, error) {
	g.call = call
	return g.Generation.StartRun(ctx, tenant, who, call)
}

func TestStartRun_Recipients_DefaultToTheStarter(t *testing.T) {
	someone := portauth.Recipient{Kind: "department", ID: uuid.New()}
	cases := []struct {
		name  string
		given []authoring.Recipient
		want  func(starter uuid.UUID) []authoring.Recipient
	}{
		{"no recipients named", nil, func(starter uuid.UUID) []authoring.Recipient {
			return []authoring.Recipient{{Kind: "user", ID: starter}}
		}},
		{"an empty list", []authoring.Recipient{}, func(starter uuid.UUID) []authoring.Recipient {
			return []authoring.Recipient{{Kind: "user", ID: starter}}
		}},
		{"recipients named", []authoring.Recipient{someone}, func(uuid.UUID) []authoring.Recipient { return []authoring.Recipient{someone} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAutomationEnv(t, nil)
			recorder := &authoringRecipientsGeneration{Generation: e.gen}
			d := e.deps
			d.Generation = recorder
			svc := svcauth.New(d)

			v, _, err := svc.StartRun(e.ctx, e.preparator, &write.Key{Value: "recipients", Fingerprint: "recipients"}, e.tender, e.deliverable,
				svcauth.RunStart{AutoRelease: true, Recipients: tc.given})

			require.NoError(t, err)
			want := tc.want(e.preparator.UserID)
			assert.Equal(t, want, recorder.call.Recipients, "the start call carries the recipients")
			stored, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
			require.NoError(t, err)
			assert.Equal(t, want, stored.Recipients, "the run stores the recipients")
		})
	}
}

func TestStartRunRoute_InPreparationIsAcceptedAndItsKeyTakesNoOtherBody(t *testing.T) {
	e := newAuthHTTP(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	path, key := e.path("deliverables", e.deliverable.String(), "automation-runs"), uuid.NewString()
	start := func(release bool) *apiResponse {
		return e.api.do(e.preparator, http.MethodPost, path, map[string]any{"auto_release_outline": release}, "Idempotency-Key", key)
	}

	start(false).ok(t, http.StatusCreated)
	start(true).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")

	var runs int
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (SELECT count(*) FROM automation_run WHERE deliverable_id = $1),
		(SELECT state::text FROM deliverable WHERE id = $1)`, e.deliverable).Scan(&runs, &state))
	assert.Equal(t, 1, runs)
	assert.Equal(t, "in_preparation", state, "a start does not move the Deliverable")
}

func TestStartRefusalsAndPrincipal(t *testing.T) {
	e := newAutomationEnv(t, errcode.New(errcode.AutomationPrincipalRevoked, ""))
	_, _, err := e.start(e.preparator, "s1")
	assert.Equal(t, "AUTOMATION_PRINCIPAL_REVOKED", codeName(t, err), "§7.3.17 step 3")
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET eligibility = 'partially_generatable' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	_, _, err = e.start(e.preparator, "s2")
	assert.Equal(t, "DELIVERABLE_NOT_GENERATABLE", codeName(t, err), "only a generatable Deliverable runs (§7.3.17 step 2)")
}

func TestStartRunRetryOfAClaimedKeyIgnoresItsOwnRun(t *testing.T) {
	e := newAutomationEnv(t, nil)
	first, _, err := e.start(e.preparator, "claimed-key")
	require.NoError(t, err)
	require.Equal(t, 1, e.gen.starts)
	// The request died after it committed the run and the claim, so the key has no answer.
	// A completed key never moves back to in flight (LLD §10.3), so the claim is rewritten as a new row.
	authoringExec(t, `WITH old AS (DELETE FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'claimed-key' RETURNING *)
		INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
		SELECT tenant_id, idempotency_key, fingerprint, now() + interval '1 hour', expires_at FROM old`, e.id.TenantID)

	_, _, err = e.start(e.preparator, "claimed-key")
	assert.Equal(t, "IDEMPOTENCY_KEY_IN_FLIGHT", codeName(t, err), "a retry during the lease waits")
	assert.Equal(t, 1, e.gen.starts)
	_, _, err = e.start(e.preparator, "another-key")
	assert.Equal(t, "AUTOMATION_RUN_LIVE", codeName(t, err), "another key still meets the live run")

	authoringExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'claimed-key'`, e.id.TenantID)
	retried, _, err := e.start(e.preparator, "claimed-key")
	require.NoError(t, err, "a retry after the lease takes the request over")
	assert.Equal(t, first.ID, retried.ID)
	assert.Equal(t, 2, e.gen.starts, "the takeover repeats the call with the run id as key")
}

func TestOutlineReleaseAndGenerationEvents(t *testing.T) {
	e := newAutomationEnv(t, nil)
	v, _, err := e.start(e.preparator, "s1")
	require.NoError(t, err)
	release := func(id identity.Identity, key string, version int) (svcauth.RunView, error) {
		return e.svc.ReleaseOutline(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, e.deliverable, version)
	}
	_, err = release(e.preparator, "r1", 1)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a reviewer of the Deliverable or a Tender Admin releases (§7.3.18 step 1)")
	e.gen.approveErr = errcode.New(errcode.OutlineVersionStale, "")
	_, err = release(e.reviewer, "r2", 1)
	assert.Equal(t, "OUTLINE_VERSION_STALE", codeName(t, err))
	two := 2
	e.gen.state = portauth.RunState{OutlineState: "approved", OutlineVersion: &two}
	released, err := release(e.reviewer, "r3", 2)
	require.NoError(t, err, "an outline already approved at the version counts as released (§7.3.18 step 5)")
	assert.Equal(t, authoring.RunOutlineReleased, released.State())
	assert.False(t, *released.OutlineAutomatic)
	// A repeat of the key answers the stored run without asking the subsystem again, which would now refuse it.
	e.gen.approveErr = errcode.New(errcode.OutlineVersionStale, "")
	entries := len(entryTypes(t, e.tender))
	replayed, err := release(e.reviewer, "r3", 2)
	require.NoError(t, err)
	assert.Equal(t, released.ID, replayed.ID)
	assert.Len(t, entryTypes(t, e.tender), entries)
	e.gen.approveErr = nil
	_, err = release(e.reviewer, "r4", 3)
	assert.Equal(t, "OUTLINE_NOT_READY", codeName(t, err))

	scope := e.section(t, "scope")
	event := func(typ string, in svcauth.GenerationEvent) {
		t.Helper()
		in.ID, in.Type, in.TenantID, in.GenerationID, in.At = uuid.NewString(), typ, e.id.TenantID, *v.GenerationID, time.Now()
		p, err := e.svc.PrepareGeneration(e.ctx, in)
		require.NoError(t, err)
		require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
			return e.svc.ApplyGeneration(ctx, in, p)
		}))
	}
	event(svcauth.SectionCompleted, svcauth.GenerationEvent{SectionRef: "scope", State: "gap"})
	event(svcauth.SectionCompleted, svcauth.GenerationEvent{SectionRef: "scope", State: "gap"})
	var open int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND source = 'insufficient_evidence'
		AND state = 'open'`, scope).Scan(&open))
	assert.Equal(t, 1, open, "a Section left as a gap raises one insufficient-evidence gap (§6.2.3.10)")
	event(svcauth.SectionCompleted, svcauth.GenerationEvent{SectionRef: "scope", State: "complete"})
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND source = 'insufficient_evidence'
		AND resolution = 're_extracted'`, scope).Scan(&open))
	assert.Equal(t, 1, open, "a completed Section closes it as re-extracted")

	event(svcauth.GenerationProgressed, svcauth.GenerationEvent{ProgressSeq: 4})
	_, ok := e.cache.Get(e.ctx, svcauth.ProgressKey(e.id.TenantID, v.ID))
	assert.True(t, ok, "progress is kept in the advisory cache, not in a row")
	event(svcauth.GenerationFailed, svcauth.GenerationEvent{Reason: "planet_aligned"})
	ended, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.EndInternal, *ended.EndReason, "an unknown reason ends the run as internal (§7.3.19 step 5)")
	event(svcauth.GenerationCompleted, svcauth.GenerationEvent{Kind: "document"})
	again, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.EndInternal, *again.EndReason, "a run is ended once (§7.3.19 step 6)")
	var written, named int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE actor_subject_id = $2) FROM evidence_log
		WHERE chain_key = $1 AND actor_sub_at_time = 'tender-service/llm_generation'`, e.tender, e.principal).Scan(&written, &named))
	assert.Positive(t, written)
	assert.Equal(t, written, named, "what the consumer records for a run names its automation principal (§7.3.27)")

	unknown := svcauth.GenerationEvent{ID: "x", Type: svcauth.GenerationCompleted, TenantID: e.id.TenantID, GenerationID: "missing", TenderID: &e.tender}
	p, err := e.svc.PrepareGeneration(e.ctx, unknown)
	require.NoError(t, err)
	assert.Nil(t, p, "an event of no run is skipped")
}

func TestAutomaticOutlineReleaseUsesThePrincipal(t *testing.T) {
	e := newAutomationEnv(t, nil)
	v, _, err := e.start(e.preparator, "s1")
	require.NoError(t, err)
	in := svcauth.GenerationEvent{ID: "o1", Type: svcauth.OutlineReady, TenantID: e.id.TenantID, GenerationID: *v.GenerationID, OutlineVersion: 1}
	p, err := e.svc.PrepareGeneration(e.ctx, in)
	require.NoError(t, err)
	assert.Equal(t, e.principal, e.gen.lastCaller.UserID, "the automatic release carries the automation principal (§7.3.18 step 6)")
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.ApplyGeneration(ctx, in, p)
	}))
	r, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.True(t, *r.OutlineAutomatic)
	assert.Equal(t, e.preparator.UserID, *r.OutlineReleasedBy, "released by the starter")
	assert.Contains(t, entryTypes(t, e.tender), "OutlineReleased")
}

func TestSubmissionFromAGeneration(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{
		TenantID: e.id.TenantID, GenerationID: gid, SectionID: scope, ArtefactID: "art-9", VersionNo: 2,
	}))
	e.gen.version = portauth.SectionVersion{Text: "Scope with liquidated damages.", Unsupported: 1}
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	got, _, err := e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: "g1", Fingerprint: "g1"}, e.tender, scope,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: &gid})
	require.NoError(t, err)
	assert.Equal(t, gid, *got.Version.GenerationID)
	var gaps int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND source = 'unsupported_statement'`,
		scope).Scan(&gaps))
	assert.Equal(t, 1, gaps, "an unsupported claim raises an unsupported-statement gap (§7.3.20 step 15)")
	s, err = e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	_, _, err = e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: "g2", Fingerprint: "g2"}, e.tender, scope,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: &gid})
	assert.Equal(t, "GENERATION_VERSION_ALREADY_RECORDED", codeName(t, err), "§7.3.6 step 6")
	other := "assist-unknown"
	_, _, err = e.svc.SubmitGeneration(e.ctx, e.preparator, &write.Key{Value: "g3", Fingerprint: "g3"}, e.tender, scope,
		svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: &other})
	assert.Equal(t, "GENERATION_VERSION_NOT_FOUND", codeName(t, err))
}

func TestGenerationSubmission_SameKeyCompletesBeforeTheTransaction_AnswersTheRecordedVersionAsAReplay(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{
		TenantID: e.id.TenantID, GenerationID: gid, SectionID: scope, ArtefactID: "art-9", VersionNo: 2,
	}))
	e.gen.version = portauth.SectionVersion{Text: "Scope with liquidated damages."}
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	key := &write.Key{Value: "dup", Fingerprint: "dup"}
	in := svcauth.Submission{SectionRecordVersion: s.RecordVersion, GenerationID: &gid}
	var first svcauth.Submitted
	hooked := &submissionHookCrypto{Encrypter: openCrypto{}, hook: func() {
		var err error
		first, _, err = e.svc.SubmitGeneration(e.ctx, e.preparator, key, e.tender, scope, in)
		require.NoError(t, err)
	}}
	deps := e.deps
	deps.Crypto = hooked

	got, replayed, err := svcauth.New(deps).SubmitGeneration(e.ctx, e.preparator, key, e.tender, scope, in)

	require.NoError(t, err)
	require.True(t, hooked.ran, "the same key completed between the read and the transaction")
	assert.True(t, replayed, "the duplicate that finds the key complete is a replay")
	require.NotEqual(t, uuid.Nil, first.Version.ID)
	assert.Equal(t, first.Version.ID, got.Version.ID, "it answers the recorded version, not an empty one")
	assert.Equal(t, first.SectionState, got.SectionState)
	var versions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, scope).Scan(&versions))
	assert.Equal(t, 1, versions)
}

func TestAssistanceRelayKeepsTheVerdict(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	gid := "g-" + uuid.NewString()
	frames := "event: draft\ndata: {\"delta\":\"The scope \"}\n\nevent: verdict\ndata: {\"generation_id\":\"" + gid + "\",\"artefact_id\":\"a-7\",\"version_no\":3}\n\n"
	e.gen.frames = frames
	stream, err := e.svc.RequestGeneration(e.ctx, e.preparator, "k1", e.tender, scope, svcauth.GenerationRequest{Prompt: "Write the scope."})
	require.NoError(t, err)
	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Equal(t, frames, string(body), "the frames pass unchanged (§7.3.16 step 6)")
	c, err := e.store.Citation(e.ctx, e.id.TenantID, gid)
	require.NoError(t, err)
	assert.Equal(t, scope, c.SectionID)
	assert.Equal(t, 3, c.VersionNo)
	assert.NotContains(t, entryTypes(t, e.tender), "ContentSubmitted", "a draft is no record until a person submits it (§7.3.16 step 8)")
}

func TestClosedTenderEndsStartingRuns(t *testing.T) {
	e := newAutomationEnv(t, nil)
	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	v, _, err := e.start(e.preparator, "s1")
	require.NoError(t, err)
	stages := svcauth.NewStages(e.store, svclc.NewGate(e.tenders), pgevidence.NewLog(), postgres.NewOutbox())
	t1, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
	require.NoError(t, err)
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return stages.OnTenderClosed(ctx, t1)
	}))
	r, err := e.store.Run(e.ctx, e.id.TenantID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.EndCancelled, *r.EndReason, "a run in Starting ends as cancelled in the closing transaction (§6.2.3.14)")
}

// failEachCall fails every dependency call of op in turn. A failed run must end in the injected error; settle then
// restores what the failed run left on purpose (a claimed key, a run committed in Starting). It returns the failed calls
// and the answer of the first run that no failure reached.
func failEachCall(t *testing.T, f *armedFaults, op func(attempt int) error, settle func(call string)) (failed []string, answer error) {
	t.Helper()
	for call := 1; call <= 300; call++ {
		f.arm(call)
		err := op(call)
		name, fired := f.result()
		f.arm(0)
		if !fired {
			return failed, err
		}
		failed = append(failed, name)
		require.Error(t, err, "a failed %s must end the operation", name)
		assert.ErrorIs(t, err, f.err, "a failed %s is the cause", name)
		if settle != nil {
			settle(name)
		}
	}
	require.Fail(t, "the operation made more than 300 dependency calls")
	return failed, nil
}

// dropRuns removes the runs of the Deliverable, which the sweep of a start leaves in Starting after a failed run.
func (e *automationEnv) dropRuns(t *testing.T) {
	t.Helper()
	_, err := digestConn(t).Exec(context.Background(), `DELETE FROM automation_run WHERE tenant_id = $1 AND deliverable_id = $2`, e.id.TenantID, e.deliverable)
	require.NoError(t, err)
}

// endRuns ends the live runs of the Deliverable as cancelled, so that the next start is allowed and a job pass of
// another test finds nothing of this tenant to claim.
func (e *automationEnv) endRuns(t *testing.T) {
	t.Helper()
	_, err := digestConn(t).Exec(context.Background(), `UPDATE automation_run SET ended_at = now(), end_reason = 'cancelled'
		WHERE tenant_id = $1 AND deliverable_id = $2 AND ended_at IS NULL`, e.id.TenantID, e.deliverable)
	require.NoError(t, err)
}

func TestStartRunFailsOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	f := newArmedFaults(t)
	// A refused or unanswered call is the start's own answer, not a failure: the run ends or waits in Starting.
	f.spare("Generation.StartRun")
	svc := e.failing(f)

	var started svcauth.RunView
	failed, answer := failEachCall(t, f, func(attempt int) error {
		var err error
		started, _, err = svc.StartRun(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("start-%d", attempt), Fingerprint: "start"}, e.tender,
			e.deliverable, svcauth.RunStart{AutoRelease: true})
		return err
	}, func(string) { e.dropRuns(t) })
	require.NoError(t, answer)
	for _, call := range []string{"Entitlements.Get", "Principals.Principal", "Store.LiveRun", "Store.InsertRun", "Evidence.Append", "Store.SetRunGeneration",
		"Writes.Replay", "Tenders.Load", "Reads.Deliverable", "Engine.OpenSteps"} {
		if call != "Writes.Replay" {
			assert.Contains(t, failed, call)
		}
	}
	assert.Equal(t, authoring.RunStarted, started.State())
	assert.Positive(t, e.gen.starts, "the run no failure reached called the generation subsystem")
}

func TestStartRefusedByTheGenerationSubsystemFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	f := newArmedFaults(t)
	svc := e.failing(f)
	e.gen.startErr = errcode.Wrap(errcode.GenerationQuotaExhausted, "", errors.Join(portauth.ErrRefused, errors.New("429")))
	f.spare("Generation.StartRun")

	failed, answer := failEachCall(t, f, func(attempt int) error {
		_, _, err := svc.StartRun(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("refused-%d", attempt), Fingerprint: "start"}, e.tender,
			e.deliverable, svcauth.RunStart{})
		return err
	}, func(string) { e.dropRuns(t) })
	assert.Equal(t, "GENERATION_QUOTA_EXHAUSTED", codeName(t, answer), "the refusal is the key's answer")
	assert.Contains(t, failed, "Store.EndRun", "the refused run is ended in the answering transaction")
	assert.Contains(t, failed, "Store.Run")
}

func TestStartIsRefusedBeforeAnyRunIsWritten(t *testing.T) {
	e := newAutomationEnv(t, nil)
	tenant := e.id.TenantID
	start := func(key string) error {
		_, _, err := e.start(e.preparator, key)
		return err
	}
	runs := func() int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM automation_run WHERE tenant_id = $1`, tenant).Scan(&n))
		return n
	}
	before := tenantRows(t, tenant)

	e.deps.Entitlements = &fixedEntitlements{state: "suspended"}
	e.svc = svcauth.New(e.deps)
	assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, start("suspended")), "a suspended tenant starts no work (§16)")
	e.deps.Entitlements = &fixedEntitlements{state: "active"}
	e.svc = svcauth.New(e.deps)

	asAdmin := func(key string) error {
		_, _, err := e.start(e.id, key)
		return err
	}
	for _, step := range []struct{ state, want string }{
		{"in_preparation", ""}, {"in_review", "DELIVERABLE_STATE_CONFLICT"}, {"abandoned", "DELIVERABLE_ABANDONED"},
	} {
		_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, e.deliverable, step.state)
		require.NoError(t, err)
		if step.want != "" {
			assert.Equal(t, step.want, codeName(t, asAdmin("state-"+step.state)), "a Deliverable in state %s takes no run (§7.3.17 step 2)", step.state)
		}
	}
	assert.Equal(t, 0, runs())
	assert.Equal(t, before["automation_run"], tenantRows(t, tenant)["automation_run"])

	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'not_started' WHERE id = $1`, e.deliverable)
	assert.Error(t, err, "the state machine of the Deliverable has no way back from abandoned")
	assert.Equal(t, 0, runs())
}

// blindToLiveRuns answers that no run is live, as a read made just before a concurrent start commits would.
type blindToLiveRuns struct{ portauth.Store }

func (blindToLiveRuns) LiveRun(context.Context, uuid.UUID, uuid.UUID) (authoring.Run, error) {
	return authoring.Run{}, authoring.ErrNotFound
}

func TestConcurrentStartLeavesOneLiveRun(t *testing.T) {
	e := newAutomationEnv(t, nil)
	first, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	e.deps.Store = blindToLiveRuns{e.store}
	e.svc = svcauth.New(e.deps)

	_, _, err = e.start(e.preparator, "second")
	assert.Equal(t, "AUTOMATION_RUN_LIVE", codeName(t, err), "the unique live run of the Deliverable refuses the insert (§7.3.17 step 2)")
	var live int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM automation_run WHERE tenant_id = $1 AND deliverable_id = $2
		AND ended_at IS NULL`, e.id.TenantID, e.deliverable).Scan(&live))
	assert.Equal(t, 1, live)
	got, err := e.store.Run(e.ctx, e.id.TenantID, first.ID)
	require.NoError(t, err)
	assert.Nil(t, got.EndedAt, "the first run is untouched")
}

func TestRunReadsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	tenant := e.id.TenantID
	first, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	e.endRuns(t)
	second, _, err := e.start(e.preparator, "second")
	require.NoError(t, err)
	f := newArmedFaults(t)
	svc := e.failing(f)

	var page []svcauth.RunView
	var next *uuid.UUID
	failed := sweepInSubtest(t, "list", f, tenant, func(int) error {
		var err error
		page, next, err = svc.Runs(e.ctx, e.id, e.tender, e.deliverable, uuid.Nil, 1)
		return err
	})
	assert.Contains(t, failed, "Store.Runs")
	require.Len(t, page, 1)
	require.NotNil(t, next, "a second run follows the page")
	rest, next, err := e.svc.Runs(e.ctx, e.id, e.tender, e.deliverable, *next, 1)
	require.NoError(t, err)
	assert.Nil(t, next)
	assert.Len(t, rest, 1)
	assert.ElementsMatch(t, []uuid.UUID{first.ID, second.ID}, []uuid.UUID{page[0].ID, rest[0].ID})
	_, _, err = e.svc.Runs(e.ctx, e.id, e.tender, uuid.New(), uuid.Nil, 1)
	assert.Equal(t, "DELIVERABLE_NOT_FOUND", codeName(t, err))

	// The progress of a live run is read from the generation subsystem; a failed read leaves the run without it.
	fp := newArmedFaults(t)
	fp.spare("Generation.Run")
	svcP := e.failing(fp)
	var one svcauth.RunView
	failed = sweepInSubtest(t, "one", fp, tenant, func(int) error {
		var err error
		one, err = svcP.RunOf(e.ctx, e.id, e.tender, second.ID)
		return err
	})
	assert.Contains(t, failed, "Store.Run")
	assert.Contains(t, failed, "Reads.Deliverable")
	require.NotNil(t, one.Progress, "a live run carries its progress")
	fq := newArmedFaults(t)
	svcQ := e.failing(fq)
	fq.arm(0)
	seen := false
	for call := 1; call <= 20 && !seen; call++ {
		fq.arm(call)
		got, err := svcQ.RunOf(e.ctx, e.id, e.tender, second.ID)
		name, fired := fq.result()
		require.True(t, fired)
		if name == "Generation.Run" {
			require.NoError(t, err, "a progress that cannot be read does not fail the read")
			assert.Nil(t, got.Progress)
			seen = true
		}
	}
	require.True(t, seen)
	fq.arm(0)
	ended, err := e.svc.RunOf(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.Nil(t, ended.Progress, "an ended run is not read from the generation subsystem")
	_, err = e.svc.RunOf(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "AUTOMATION_RUN_NOT_FOUND", codeName(t, err))
	_, err = admin(t).Exec(context.Background(), `DELETE FROM automation_run WHERE id = $1`, first.ID)
	require.NoError(t, err)
}

func TestGenerationProgressOfARunOrADraft(t *testing.T) {
	e := newAutomationEnv(t, nil)
	tenant := e.id.TenantID
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	scope := e.section(t, "scope")
	draftGeneration := "draft-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: tenant, GenerationID: draftGeneration, SectionID: scope, ArtefactID: "art-3", VersionNo: 1}))
	e.gen.state = portauth.RunState{Status: "running"}
	f := newArmedFaults(t)
	svc := e.failing(f)

	var state portauth.RunState
	var runID *uuid.UUID
	failed := sweepInSubtest(t, "run", f, tenant, func(int) error {
		var err error
		state, runID, err = svc.GenerationProgress(e.ctx, e.id, e.tender, *run.GenerationID)
		return err
	})
	assert.Contains(t, failed, "Generation.Run")
	assert.Contains(t, failed, "Tenders.Load")
	require.NotNil(t, runID)
	assert.Equal(t, run.ID, *runID, "a run's generation names the run")
	assert.Equal(t, "running", state.Status)

	failed = sweepInSubtest(t, "draft", f, tenant, func(int) error {
		var err error
		state, runID, err = svc.GenerationProgress(e.ctx, e.id, e.tender, draftGeneration)
		return err
	})
	assert.Contains(t, failed, "Generation.Run")
	assert.Nil(t, runID, "an Assistance draft belongs to no run")

	for _, call := range []struct{ generation, target string }{
		{*run.GenerationID, "Store.RunByGeneration"}, {*run.GenerationID, "Reads.Deliverable"},
		{draftGeneration, "Store.Citation"}, {draftGeneration, "Reads.Section"},
	} {
		unspared := newArmedFaults(t)
		other := e.failing(unspared)
		err := failNamedCall(t, unspared, call.target, func() error {
			_, _, err := other.GenerationProgress(e.ctx, e.id, e.tender, call.generation)
			return err
		})
		assert.ErrorIs(t, err, unspared.err, "a failed %s is the failure, not an unknown generation", call.target)
		_, isCode := errcode.As(err)
		assert.False(t, isCode)
	}

	_, _, err = e.svc.GenerationProgress(e.ctx, e.id, e.tender, "unknown")
	assert.Equal(t, "GENERATION_NOT_FOUND", codeName(t, err), "a generation of neither a run nor a draft")
	other := uuid.New()
	_, _, err = e.svc.GenerationProgress(e.ctx, e.id, other, *run.GenerationID)
	require.Error(t, err, "another Tender's id reads nothing of this one")
	e.endRuns(t)
}

func TestOutlineReleaseAndCancelFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	tenant := e.id.TenantID
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	f := newArmedFaults(t)
	// The run is read back after the commit; a failure there is swept on the replay below.
	f.spare("Store.Run")
	svc := e.failing(f)

	var released svcauth.RunView
	failed, answer := failEachCall(t, f, func(attempt int) error {
		var err error
		released, err = svc.ReleaseOutline(e.ctx, e.reviewer, &write.Key{Value: fmt.Sprintf("release-%d", attempt), Fingerprint: "r"}, e.tender, e.deliverable, 2)
		return err
	}, nil)
	require.NoError(t, answer)
	replay := newArmedFaults(t)
	replays, answer := failEachCall(t, replay, func(int) error {
		_, err := e.failing(replay).ReleaseOutline(e.ctx, e.reviewer, &write.Key{Value: fmt.Sprintf("release-%d", len(failed)+1), Fingerprint: "r"}, e.tender, e.deliverable, 2)
		return err
	}, nil)
	require.NoError(t, answer, "the key answers with its run")
	assert.Equal(t, []string{"Tenders.Load", "Store.Run"}, replays)
	assert.Contains(t, failed, "Store.LiveRun")
	assert.Contains(t, failed, "Generation.ApproveOutline")
	assert.Contains(t, failed, "Store.ReleaseOutline")
	assert.Contains(t, failed, "Evidence.Append")
	assert.Equal(t, authoring.RunOutlineReleased, released.State())
	_, err = svc.ReleaseOutline(e.ctx, e.reviewer, &write.Key{Value: "release-again", Fingerprint: "r"}, e.tender, e.deliverable, 2)
	assert.Equal(t, "OUTLINE_NOT_READY", codeName(t, err), "a run whose outline is released takes no second release")
	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'OutlineReleased'`,
		e.tender).Scan(&entries))
	assert.Equal(t, 1, entries, "the failed runs appended no release entry")

	current, err := e.store.Run(e.ctx, tenant, run.ID)
	require.NoError(t, err)
	failed, answer = failEachCall(t, f, func(attempt int) error {
		_, err := svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("cancel-%d", attempt), Fingerprint: "c"}, e.tender, run.ID, current.RecordVersion)
		return err
	}, nil)
	require.NoError(t, answer)
	replays, answer = failEachCall(t, replay, func(int) error {
		_, err := e.failing(replay).CancelRun(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("cancel-%d", len(failed)+1), Fingerprint: "c"}, e.tender, run.ID, current.RecordVersion)
		return err
	}, nil)
	require.NoError(t, answer)
	assert.Equal(t, []string{"Tenders.Load", "Store.Run"}, replays)
	assert.Contains(t, failed, "Generation.CancelRun", "a started run is cancelled at the generation subsystem first")
	assert.Contains(t, failed, "Store.EndRun")
	ended, err := e.store.Run(e.ctx, tenant, run.ID)
	require.NoError(t, err)
	require.NotNil(t, ended.EndedAt)

	// A run in Starting has no generation to cancel: the key writes locally.
	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	starting, started, err := e.start(e.preparator, "starting")
	require.NoError(t, err)
	require.False(t, started)
	cancels := e.gen.cancels
	failed, answer = failEachCall(t, f, func(attempt int) error {
		_, err := svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("cancel-starting-%d", attempt), Fingerprint: "c"}, e.tender, starting.ID, starting.RecordVersion)
		return err
	}, nil)
	require.NoError(t, answer)
	assert.Contains(t, failed, "Store.EndStartingRun")
	assert.Equal(t, cancels, e.gen.cancels, "a run in Starting is cancelled with no call")
	e.endRuns(t)
}

func TestCancelAndReleaseRefusals(t *testing.T) {
	e := newAutomationEnv(t, nil)
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	stranger := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	_, err = e.svc.CancelRun(e.ctx, stranger, &write.Key{Value: "stranger", Fingerprint: "s"}, e.tender, run.ID, run.RecordVersion)
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "the starter, the holder of the prepare step or a Tender Admin cancels (§7.3.19 step 1)")
	_, err = e.svc.CancelRun(e.ctx, e.id, &write.Key{Value: "unknown", Fingerprint: "u"}, e.tender, uuid.New(), 1)
	assert.Equal(t, "AUTOMATION_RUN_NOT_FOUND", codeName(t, err))
	_, err = e.svc.ReleaseOutline(e.ctx, e.reviewer, &write.Key{Value: "no-deliverable", Fingerprint: "n"}, e.tender, uuid.New(), 1)
	assert.Equal(t, "DELIVERABLE_NOT_FOUND", codeName(t, err))
	e.endRuns(t)
	_, err = e.svc.ReleaseOutline(e.ctx, e.reviewer, &write.Key{Value: "no-run", Fingerprint: "n"}, e.tender, e.deliverable, 1)
	assert.Equal(t, "AUTOMATION_RUN_NOT_FOUND", codeName(t, err), "a Deliverable with no live run has no outline to release")
}

func TestCancelRunOfAnotherTenantIsNotFoundAndStaysLive(t *testing.T) {
	mine := newAutomationEnv(t, nil)
	theirs := newAutomationEnv(t, nil)
	run, _, err := theirs.start(theirs.preparator, "theirs")
	require.NoError(t, err)

	_, err = mine.svc.CancelRun(mine.ctx, mine.id, &write.Key{Value: "cross-tenant", Fingerprint: "x"}, mine.tender, run.ID, run.RecordVersion)

	assert.Equal(t, "AUTOMATION_RUN_NOT_FOUND", codeName(t, err), "the run read is scoped by tenant")
	current, err := theirs.store.Run(theirs.ctx, theirs.id.TenantID, run.ID)
	require.NoError(t, err)
	assert.Nil(t, current.EndedAt, "the other tenant's run stays live")
	assert.Zero(t, mine.gen.cancels+theirs.gen.cancels, "no cancel reaches the generation subsystem")
}

// authoringEndsFirst ends the run through another writer, committed on its own connection, just before the first end-run
// update of the cancel, so that the update finds no live run.
type authoringEndsFirst struct {
	portauth.Store
	t     *testing.T
	ran   int
	other string
}

func (s *authoringEndsFirst) EndRun(ctx context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error) {
	if s.ran == 0 {
		s.ran++
		_, err := admin(s.t).Exec(context.Background(), `UPDATE automation_run SET ended_at = now(), end_reason = $2 WHERE id = $1`, r.ID, s.other)
		require.NoError(s.t, err)
	}
	return s.Store.EndRun(ctx, r, at, reason)
}

func TestCancelRunLosingTheEndRaceAnswersTheRunAsStoredWithoutAnEntry(t *testing.T) {
	e := newAutomationEnv(t, nil)
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	hook := &authoringEndsFirst{Store: e.store, t: t, other: authoring.EndCompleted}
	e.deps.Store = hook
	e.svc = svcauth.New(e.deps)
	before := count(entryTypes(t, e.tender), "AutomationRunEnded")

	got, err := e.svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: "race", Fingerprint: "r"}, e.tender, run.ID, run.RecordVersion)

	require.NoError(t, err)
	require.Equal(t, 1, hook.ran, "the other writer ended the run before the cancel's update")
	assert.Equal(t, authoring.RunEnded, got.State())
	require.NotNil(t, got.EndReason)
	assert.Equal(t, authoring.EndCompleted, *got.EndReason, "the answer is the run as stored now")
	assert.Equal(t, before, count(entryTypes(t, e.tender), "AutomationRunEnded"), "the lost update appends no entry")
}

// authoringStartAnswersFirst stores the run's generation identity through another writer, committed on its own
// connection, just before the first end of a run in Starting, so that the end finds a run that has started.
type authoringStartAnswersFirst struct {
	portauth.Store
	t    *testing.T
	base context.Context
	ran  int
}

func (s *authoringStartAnswersFirst) EndStartingRun(ctx context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error) {
	if s.ran == 0 {
		s.ran++
		_, err := s.SetRunGeneration(s.base, r, "gen-late-"+r.ID.String(), "art-late")
		require.NoError(s.t, err)
	}
	return s.Store.EndStartingRun(ctx, r, at, reason)
}

func TestCancelRun_StartAnswerLandsBeforeTheEnd_CancelsTheGenerationAndEndsTheRun(t *testing.T) {
	e := newAutomationEnv(t, nil)
	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	run, started, err := e.start(e.preparator, "unanswered")
	require.NoError(t, err)
	require.False(t, started, "the start got no answer, so the run is in Starting")
	hook := &authoringStartAnswersFirst{Store: e.store, t: t, base: e.ctx}
	e.deps.Store = hook
	e.svc = svcauth.New(e.deps)
	cancels := e.gen.cancels

	got, err := e.svc.CancelRun(e.ctx, e.preparator, &write.Key{Value: "late-answer", Fingerprint: "l"}, e.tender, run.ID, run.RecordVersion)

	require.NoError(t, err)
	require.Equal(t, 1, hook.ran, "the start answer landed before the cancel's update")
	assert.Equal(t, cancels+1, e.gen.cancels, "the generation subsystem is asked to cancel the generation")
	assert.Equal(t, authoring.RunEnded, got.State())
	require.NotNil(t, got.GenerationID)
	assert.Equal(t, "gen-late-"+run.ID.String(), *got.GenerationID)
	e.endRuns(t)
}
