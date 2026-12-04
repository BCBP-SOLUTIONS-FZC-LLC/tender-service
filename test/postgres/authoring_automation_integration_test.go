//go:build integration

package postgres_test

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
}

func (f *fakeGeneration) Draft(context.Context, uuid.UUID, portauth.Caller, portauth.DraftCall) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(f.frames)), nil
}

func (f *fakeGeneration) StartRun(_ context.Context, _ uuid.UUID, who portauth.Caller, call portauth.RunCall) (portauth.RunStarted, error) {
	f.starts++
	f.lastCaller = who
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
	e.svc = svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"), Grants: e.grants,
		Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts:  svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Generation: gen, Principals: fixedPrincipal{id: principal, err: principalErr}, Entitlements: &fixedEntitlements{state: "active"},
		Limiter: ratelimit.New(nil), GenerationLimit: ratelimit.Limit{PerUser: 10, PerTenant: 120},
	})
	return &automationEnv{reviewEnv: e, gen: gen, principal: principal}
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
		Tx: postgres.NewTransactor(loop), Store: loopStore, Reads: loopStore, Tenders: svclc.NewLockGate(pglc.NewStore(loop)),
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: e.cache, Generation: e.gen,
	})
	n, err := job.RunsPass(context.Background(), svcauth.RunsConfig{
		Batch: 10, Lease: time.Minute, Interval: 5 * time.Minute, StartWindow: 10 * time.Minute, QuietBound: 30 * time.Minute,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	retried, err := e.store.Run(e.ctx, e.id.TenantID, pending.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.RunStarted, retried.State(), "the job repeats the start with the run id as key (§7.3.26 item 3)")
	assert.Equal(t, e.preparator.UserID, e.gen.lastCaller.UserID, "with the starter's stored headers")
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
