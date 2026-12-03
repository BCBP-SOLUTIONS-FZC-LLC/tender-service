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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/logger"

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

func NewServer(port int, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
	}
}

func SignalStop() <-chan struct{} {
	stop := make(chan struct{})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-sig; close(stop) }()
	return stop
}
