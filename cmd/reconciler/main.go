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
	"os"
	"sort"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/boot"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Job is one workload of §15.2 run by this binary.
type Job struct {
	// Phase is the release phase whose feature the job serves (LLD §1.3).
	Phase int
	// Run does one run of the job. Nil means the job's logic is not built yet.
	Run func(ctx context.Context, cfg *config.Config, log port.Logger) error
}

// jobs are the CronJobs and one-off Jobs of §15.2. The loops of §15.4 run in
// the worker, not here.
var jobs = map[string]Job{
	"approval_reconciler":       {Phase: 1},
	"decision_step":             {Phase: 1},
	"archive_expansion":         {Phase: 1},
	"deadline":                  {Phase: 1},
	"deadline_daily":            {Phase: 1},
	"risk_reconciler":           {Phase: 1},
	"authoring_runs":            {Phase: 1},
	"authoring_projection":      {Phase: 1},
	"authoring_projection_full": {Phase: 1},
	"authoring_alignment":       {Phase: 1},
	"projection_rebuild":        {Phase: 1},
	"durability_reconciler":     {Phase: 1},
	"chain_verification":        {Phase: 1},
	"chain_verification_full":   {Phase: 1},
	"tenant_checkpoint":         {Phase: 1},
	"document_purge":            {Phase: 1},
	"retention_purge":           {Phase: 1},
	"pruning":                   {Phase: 1},
	"partition_maintenance":     {Phase: 1},
	"restore_reconciliation":    {Phase: 1},
	"company_copy_resync":       {Phase: 2},
	"erasure":                   {Phase: 2},
	"subject_access":            {Phase: 2},
	"departure":                 {Phase: 2},
	"destruction_reconciler":    {Phase: 2},
	"packaging":                 {Phase: 2},
}

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// ErrNotBuilt is returned for a job of a deployed phase whose logic is not in
// this build.
var ErrNotBuilt = errors.New("job is not built")

func main() {
	os.Exit(run(os.Args[1:], config.OSSource(), os.Stderr))
}

// deployedJobs are the job names of the deployed phases, sorted.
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
	if job.Run == nil {
		log.Error("job failed", map[string]any{"job": *name, "error": ErrNotBuilt.Error()})
		return exitFailed
	}
	if err := job.Run(context.Background(), cfg, log); err != nil {
		log.Error("job failed", map[string]any{"job": *name, "error": err.Error()})
		return exitFailed
	}
	return exitOK
}
