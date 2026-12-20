// Package boot holds the start-up steps every binary shares: configuration
// and logger, the platform HTTP library's identity, servers and signals.
package boot

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/logger"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgmetrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/metrics"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var BuildVersion = "dev"

var newLogger = func(env string) (port.Logger, error) { return logger.NewLogger(env) }

func Start(w config.Workload, src config.Source, stderr io.Writer) (*config.Config, port.Logger, bool) {
	cfg, err := config.Load(w, src)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tender-service %s: %v\n", w, err)
		return nil, nil, false
	}
	log, err := newLogger(cfg.Process.AppEnv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tender-service %s: logger: %v\n", w, err)
		return nil, nil, false
	}
	for _, msg := range cfg.Warnings {
		log.Warn("configuration", map[string]any{"warning": msg})
	}
	return cfg, log, true
}

func GinConfig(cfg *config.Config, log port.Logger) gincommon.Config {
	ratio := cfg.Process.TraceSampleRatio
	return gincommon.Config{
		Logger:       log,
		ServiceName:  cfg.Process.ServiceName,
		BuildVersion: BuildVersion,
		Domain:       cfg.Process.ObservabilityDomain,
		Environment:  cfg.Process.AppEnv,
		Tracing:      &gincommon.TracingOptions{Endpoint: cfg.Process.OTLPEndpoint, SampleRatio: &ratio},
	}
}

// NewServer reads a whole request within 30 s: every body is at most 1 MiB of JSON. It sets no WriteTimeout, which
// would cut off the document, artifact and Submission record downloads that stream a large object.
func NewServer(port int, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func SignalStop() <-chan struct{} {
	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-sig; close(stop) }()
	return stop
}

// traceRatio is the root-span sampling ratio of a workload: every span of a CronJob process is a job run, and a job
// run is always sampled (§13.6 rule 9).
func traceRatio(cfg *config.Config, jobLabel string) float64 {
	if jobLabel == metrics.LabelCronJob {
		return 1
	}
	return cfg.Process.TraceSampleRatio
}

// Telemetry starts tracing, registers the platform libraries' metrics and returns the service's own
// metrics with the given workload label (§13.1, §13.6). The returned function flushes the tracer.
func Telemetry(cfg *config.Config, log port.Logger, jobLabel string) (*metrics.Metrics, func(), error) {
	ginCfg := GinConfig(cfg, log)
	ratio := traceRatio(cfg, jobLabel)
	ginCfg.Tracing.SampleRatio = &ratio
	if cfg.Process.OTLPEndpoint == "" && os.Getenv("OTEL_TRACES_EXPORTER") == "" {
		_ = os.Setenv("OTEL_TRACES_EXPORTER", "none")
	}
	shutdown, err := gincommon.InitTracingWithConfig(gincommon.TracingConfig{
		ServiceName: ginCfg.ServiceName, BuildVersion: ginCfg.BuildVersion, Domain: ginCfg.Domain,
		Environment: ginCfg.Environment, Logger: log, Tracing: ginCfg.Tracing,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("tracing: %w", err)
	}
	_ = gincommon.ObservabilityMiddlewares(ginCfg)
	identity, reg := gincommon.MetricsConstLabels(), gincommon.MetricsRegisterer()
	warnings, err := events.InitMetrics(events.MetricsIdentityFromLabels(identity), reg)
	if err != nil {
		shutdown()
		return nil, nil, fmt.Errorf("platform-events metrics: %w", err)
	}
	for _, w := range warnings {
		log.Warn("platform-events metric not registered", map[string]any{"metric": w.Metric, "error": w.Error()})
	}
	pgWarnings, err := pgmetrics.InitWithIdentity(pgmetrics.IdentityFromLabels(identity), reg)
	if err != nil {
		shutdown()
		return nil, nil, fmt.Errorf("platform-pgcommon metrics: %w", err)
	}
	for _, w := range pgWarnings {
		log.Warn("platform-pgcommon metric not registered", map[string]any{"metric": w.Metric, "error": w.Error()})
	}
	for _, w := range sealing.InitMetrics() {
		log.Warn("platform-sealing metric not registered", map[string]any{"metric": w.Metric, "error": w.Err.Error()})
	}
	// The encryption library's collectors and spans, after gincommon's observability (LLD §16.16, §13.4).
	for _, w := range encryption.InitMetrics() {
		log.Warn("platform-encryption metric not registered", map[string]any{"metric": w.Metric, "error": w.Err.Error()})
	}
	m, err := metrics.New(reg, jobLabel)
	if err != nil {
		shutdown()
		return nil, nil, fmt.Errorf("service metrics: %w", err)
	}
	return m, shutdown, nil
}
