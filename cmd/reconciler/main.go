// Command reconciler runs one CronJob or one-off Job of LLD §15.2 per
// invocation: reconciler --job <name>. Every CronJob of the image runs this
// one binary (§17.6).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type Job struct {
	Phase int
	Run   func(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error)
}

var jobs = map[string]Job{
	"approval_reconciler":       {Phase: 1, Run: approvalReconciler},
	"decision_step":             {Phase: 1, Run: decisionStep},
	"archive_expansion":         {Phase: 1, Run: archiveExpansion},
	"deadline":                  {Phase: 1, Run: deadline},
	"deadline_daily":            {Phase: 1, Run: deadlineDaily},
	"risk_reconciler":           {Phase: 1, Run: riskReconciler},
	"authoring_runs":            {Phase: 1, Run: authoringRuns},
	"authoring_projection":      {Phase: 1, Run: authoringProjection},
	"authoring_projection_full": {Phase: 1, Run: authoringProjectionFull},
	"authoring_alignment":       {Phase: 1, Run: authoringAlignment},
	"projection_rebuild":        {Phase: 1, Run: projectionRebuild},
	"durability_reconciler":     {Phase: 1, Run: durabilityReconciler},
	"chain_verification":        {Phase: 1, Run: chainVerification},
	"chain_verification_full":   {Phase: 1, Run: chainVerificationFull},
	"tenant_checkpoint":         {Phase: 1, Run: tenantCheckpoint},
	"document_purge":            {Phase: 1, Run: documentPurge},
	"retention_purge":           {Phase: 1, Run: retentionPurge},
	"pruning":                   {Phase: 1, Run: pruning},
	"partition_maintenance":     {Phase: 1, Run: partitionMaintenance},
	restoreJob:                  {Phase: 1, Run: restoreReconciliation},
	"company_copy_resync":       {Phase: 2, Run: companyCopyResync},
	"erasure":                   {Phase: 2, Run: erasure},
	"subject_access":            {Phase: 2, Run: subjectAccess},
	"departure":                 {Phase: 2, Run: departure},
	"destruction_reconciler":    {Phase: 2, Run: destructionReconciler},
	"packaging":                 {Phase: 2, Run: packaging},
}

// restoreJob is the one job that runs while RESTORE_HOLD is set (§15.1 rule 10).
const restoreJob = "restore_reconciliation"

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

var ErrNotBuilt = errors.New("job is not built")

func main() {
	os.Exit(run(os.Args[1:], config.OSSource(), os.Stderr))
}

func deployedJobs() []string {
	var out []string
	for name, j := range jobs {
		if j.Phase <= config.DeployedPhase {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func run(args []string, src config.Source, stderr io.Writer) int {
	fs := flag.NewFlagSet("reconciler", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("job", "", "the job of LLD §15.2 to run")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	job, ok := jobs[*name]
	if !ok || job.Phase > config.DeployedPhase {
		_, _ = fmt.Fprintf(stderr, "reconciler: unknown job %q; one of %v\n", *name, deployedJobs())
		return exitUsage
	}
	cfg, log, ok := boot.Start(config.Reconciler, src, stderr)
	if !ok {
		return exitFailed
	}
	if cfg.Process.RestoreHold && *name != restoreJob {
		log.Info("job skipped under the restore hold", map[string]any{"cronjob": *name})
		return exitOK
	}
	if job.Run == nil {
		log.Error("job failed", map[string]any{"cronjob": *name, "error": ErrNotBuilt.Error()})
		return exitFailed
	}
	m, flush, err := boot.Telemetry(cfg, log, metrics.LabelCronJob)
	if err != nil {
		log.Error("job failed", map[string]any{"cronjob": *name, "error": err.Error()})
		return exitFailed
	}
	defer flush()
	runID := uuid.NewString()
	log = runLogger{Logger: log, runID: runID}
	ctx, endSpan := gincommon.NewSpanTracer("tender-service/job").StartSpan(identity.WithRun(context.Background(), runID), "job "+*name)
	defer endSpan()
	start := time.Now()
	ctx, items := port.WithItemResults(ctx)
	n, err := job.Run(ctx, cfg, m, log)
	report(cfg, m, log, *name, start, n, items, err)
	if err != nil {
		log.Error("job failed", map[string]any{"cronjob": *name, "error": err.Error()})
		return exitFailed
	}
	return exitOK
}

// runLogger adds the run id as the request and correlation id of every line of a job run (§13.2).
type runLogger struct {
	port.Logger
	runID string
}

func (l runLogger) with(f map[string]any) map[string]any {
	out := make(map[string]any, len(f)+2)
	maps.Copy(out, f)
	out["request_id"], out["correlation_id"] = l.runID, l.runID
	return out
}

func (l runLogger) Debug(msg string, f map[string]any) { l.Logger.Debug(msg, l.with(f)) }
func (l runLogger) Info(msg string, f map[string]any)  { l.Logger.Info(msg, l.with(f)) }
func (l runLogger) Warn(msg string, f map[string]any)  { l.Logger.Warn(msg, l.with(f)) }
func (l runLogger) Error(msg string, f map[string]any) { l.Logger.Error(msg, l.with(f)) }

// runItems is a job's items by result. A job returns the items it finished, unlike a loop pass, which returns the
// items it claimed.
func runItems(done int, r *port.ItemResults) map[string]int {
	items := r.Counts()
	items["done"] = done
	return items
}

// report records the run and pushes it to the Pushgateway; with no Pushgateway the push is skipped (§15.5).
func report(cfg *config.Config, m *metrics.Metrics, log port.Logger, name string, start time.Time, n int, items *port.ItemResults, err error) {
	outcome := port.JobSuccess
	if err != nil {
		outcome = port.JobError
	}
	m.JobRun(name, port.JobRun{
		Outcome: outcome, Items: runItems(n, items), Duration: time.Since(start), Succeeded: err == nil, At: time.Now(),
		Interval: cfg.Process.JobInterval, StaleAfter: cfg.Process.JobStaleAfter,
	})
	if cfg.Process.PushgatewayURL == "" {
		return
	}
	push := func() error {
		if shard, ok := m.Shard(); ok {
			return metrics.PushShard(context.Background(), cfg.Process.PushgatewayURL, name, shard, gincommon.MetricsGatherer())
		}
		return metrics.Push(context.Background(), cfg.Process.PushgatewayURL, name, gincommon.MetricsGatherer())
	}
	if perr := push(); perr != nil {
		log.Warn("metrics push failed", map[string]any{"cronjob": name, "error": perr.Error()})
	}
}
