//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// handle prepares an event and applies it in a transaction, as the consumer does, on the given service.
func (e *automationEnv) handle(svc *svcauth.Authoring, in svcauth.GenerationEvent) error {
	p, err := svc.PrepareGeneration(e.ctx, in)
	if err != nil {
		return err
	}
	return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		return svc.ApplyGeneration(ctx, in, p)
	})
}

func (e *automationEnv) event(typ string, generation string, mutate func(*svcauth.GenerationEvent)) svcauth.GenerationEvent {
	in := svcauth.GenerationEvent{ID: uuid.NewString(), Type: typ, TenantID: e.id.TenantID, GenerationID: generation, At: time.Now()}
	if mutate != nil {
		mutate(&in)
	}
	return in
}

func TestGenerationEventsFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	tenant := e.id.TenantID
	scope := e.section(t, "scope")
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	gid := *run.GenerationID
	f := newArmedFaults(t)
	svc := e.failing(f)

	failed := sweepInSubtest(t, "outline", f, tenant, func(int) error {
		return e.handle(svc, e.event(svcauth.OutlineReady, gid, func(in *svcauth.GenerationEvent) { in.OutlineVersion = 1 }))
	})
	for _, call := range []string{"Store.RunByGeneration", "Store.DeliverableByID", "Generation.ApproveOutline", "Store.ReleaseOutline", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	released, err := e.store.Run(e.ctx, tenant, run.ID)
	require.NoError(t, err)
	require.NotNil(t, released.OutlineReleasedAt, "the event no failure reached released the outline")

	failed = sweepInSubtest(t, "gap", f, tenant, func(int) error {
		return e.handle(svc, e.event(svcauth.SectionCompleted, gid, func(in *svcauth.GenerationEvent) { in.SectionRef, in.State = "scope", "gap" }))
	})
	assert.Contains(t, failed, "Crypto.Encrypt", "the gap text is sealed before the transaction")
	assert.Contains(t, failed, "Reads.Sections")
	var open int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND source = 'insufficient_evidence'
		AND state = 'open'`, scope).Scan(&open))
	assert.Equal(t, 1, open)

	failed = sweepInSubtest(t, "complete", f, tenant, func(int) error {
		return e.handle(svc, e.event(svcauth.SectionCompleted, gid, func(in *svcauth.GenerationEvent) { in.SectionRef, in.State = "scope", "complete" }))
	})
	assert.Contains(t, failed, "Store.OpenGapsOfSection")
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE section_id = $1 AND resolution = 're_extracted'`, scope).Scan(&open))
	assert.Equal(t, 1, open, "the gap is closed as re-extracted")

	failed = sweepInSubtest(t, "failed", f, tenant, func(int) error {
		return e.handle(svc, e.event(svcauth.GenerationFailed, gid, func(in *svcauth.GenerationEvent) { in.Reason = "quota_exhausted" }))
	})
	assert.Contains(t, failed, "Store.EndRun")
	ended, err := e.store.Run(e.ctx, tenant, run.ID)
	require.NoError(t, err)
	assert.Equal(t, "quota_exhausted", *ended.EndReason)

	cancelled, _, err := e.start(e.preparator, "second")
	require.NoError(t, err)
	failed = sweepInSubtest(t, "cancelled", f, tenant, func(int) error {
		return e.handle(svc, e.event(svcauth.GenerationCancelled, *cancelled.GenerationID, nil))
	})
	assert.Contains(t, failed, "Evidence.Append")
	got, err := e.store.Run(e.ctx, tenant, cancelled.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.EndCancelled, *got.EndReason)
}

func TestOutlineReadyIsSkippedWhenNothingWaitsForIt(t *testing.T) {
	e := newAutomationEnv(t, nil)
	manual, _, err := e.svc.StartRun(e.ctx, e.preparator, keyOf("manual"), e.tender, e.deliverable, svcauth.RunStart{})
	require.NoError(t, err)
	in := e.event(svcauth.OutlineReady, *manual.GenerationID, func(in *svcauth.GenerationEvent) { in.OutlineVersion = 1 })
	approvals := e.gen.approvals
	require.NoError(t, e.handle(e.svc, in))
	assert.Equal(t, approvals, e.gen.approvals, "a run that releases its outline by hand is not released by the event")

	e.gen.approveErr = errcode.New(errcode.OutlineVersionStale, "")
	e.endRuns(t)
	automatic, _, err := e.svc.StartRun(e.ctx, e.preparator, keyOf("automatic"), e.tender, e.deliverable, svcauth.RunStart{AutoRelease: true})
	require.NoError(t, err)
	require.NoError(t, e.handle(e.svc, e.event(svcauth.OutlineReady, *automatic.GenerationID, func(in *svcauth.GenerationEvent) { in.OutlineVersion = 1 })),
		"a stale outline version is dropped")
	r, err := e.store.Run(e.ctx, e.id.TenantID, automatic.ID)
	require.NoError(t, err)
	assert.Nil(t, r.OutlineReleasedAt)

	e.gen.approveErr = errors.New("the generation subsystem is down")
	err = e.handle(e.svc, e.event(svcauth.OutlineReady, *automatic.GenerationID, func(in *svcauth.GenerationEvent) { in.OutlineVersion = 1 }))
	assert.ErrorIs(t, err, e.gen.approveErr, "any other refusal asks for a redelivery")
}

func TestEventOfARunStillStartingAsksForARedelivery(t *testing.T) {
	e := newAutomationEnv(t, nil)
	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	starting, _, err := e.start(e.preparator, "starting")
	require.NoError(t, err)
	require.Equal(t, authoring.RunStarting, starting.State())

	in := e.event(svcauth.GenerationCompleted, "not-yet-known", func(in *svcauth.GenerationEvent) { in.TenderID = &e.tender })
	_, err = e.svc.PrepareGeneration(e.ctx, in)
	assert.ErrorIs(t, err, svcauth.ErrRunStarting, "the start answer has not committed")

	f := newArmedFaults(t)
	svc := e.failing(f)
	err = failNamedCallAs(t, f, "Store.StartingRunOfTender", false, func() error {
		_, err := svc.PrepareGeneration(e.ctx, in)
		return err
	})
	assert.ErrorIs(t, err, svcauth.ErrRunStarting, "a failed read also asks for a redelivery")
	assert.ErrorIs(t, err, f.err)

	e.endRuns(t)
	p, err := e.svc.PrepareGeneration(e.ctx, in)
	require.NoError(t, err)
	assert.Nil(t, p, "an event of no run and no starting run is skipped")
}

func TestProgressKeepsTheNewestEvent(t *testing.T) {
	e := newAutomationEnv(t, nil)
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	seq := func() int64 {
		raw, ok := e.cache.Get(e.ctx, svcauth.ProgressKey(e.id.TenantID, run.ID))
		require.True(t, ok)
		var p struct {
			Seq int64 `json:"seq"`
		}
		require.NoError(t, json.Unmarshal(raw, &p))
		return p.Seq
	}
	progress := func(n int64) {
		require.NoError(t, e.handle(e.svc, e.event(svcauth.GenerationProgressed, *run.GenerationID, func(in *svcauth.GenerationEvent) { in.ProgressSeq = n })))
	}
	progress(4)
	progress(3)
	assert.Equal(t, int64(4), seq(), "an older event is skipped")
	progress(5)
	assert.Equal(t, int64(5), seq())

	require.NoError(t, e.handle(e.svc, e.event(svcauth.GenerationCompleted, *run.GenerationID, func(in *svcauth.GenerationEvent) { in.Kind = "document" })))
	e.cache.Delete(e.ctx, svcauth.ProgressKey(e.id.TenantID, run.ID))
	progress(9)
	_, ok := e.cache.Get(e.ctx, svcauth.ProgressKey(e.id.TenantID, run.ID))
	assert.False(t, ok, "an ended run keeps no progress")
}

func TestSectionCompletedOfAnUnknownSectionChangesNothing(t *testing.T) {
	e := newAutomationEnv(t, nil)
	run, _, err := e.start(e.preparator, "first")
	require.NoError(t, err)
	before := tenantRows(t, e.id.TenantID)
	require.NoError(t, e.handle(e.svc, e.event(svcauth.SectionCompleted, *run.GenerationID, func(in *svcauth.GenerationEvent) { in.SectionRef, in.State = "no-such-section", "gap" })))
	after := tenantRows(t, e.id.TenantID)
	assert.Equal(t, before["gap"], after["gap"])
	assert.Equal(t, before["outbox_events"], after["outbox_events"])
	e.endRuns(t)
}

func keyOf(v string) *write.Key { return &write.Key{Value: v, Fingerprint: v} }
