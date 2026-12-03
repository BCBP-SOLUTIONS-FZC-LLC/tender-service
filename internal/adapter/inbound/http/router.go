// Package http is the inbound HTTP adapter: the router with the platform
// middleware chains, the probes, the problem rendering and the route table
// of each module.
package http

import (
	"net/http"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	UserPrefix     = "/api/v1"
	InternalPrefix = "/api/v1/internal"
)

type Routes struct {
	User     []Route
	Internal []Route
}

type Config struct {
	Gin             gincommon.Config
	AppEnv          string
	DeployedPhase   int
	RequestDeadline time.Duration
	DB              Pinger
	Info            []Dependency
	ShuttingDown    func() bool
	Routes          Routes
	FreshAuthMaxAge time.Duration
	Now             func() time.Time
	Log             port.Logger
}

func NewRouter(cfg Config) (*gin.Engine, error) {
	if cfg.AppEnv != "dev" {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.UseRawPath = true
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false
	r.HandleMethodNotAllowed = true

	cfg.Gin.RequestTimeout = cfg.RequestDeadline
	r.Use(gincommon.ObservabilityMiddlewares(cfg.Gin)...)

	ready := readyz(cfg.DB, cfg.Info, cfg.ShuttingDown)
	live := healthz(nil, 0, time.Now)
	r.GET("/healthz", live)
	r.HEAD("/healthz", live)
	r.GET("/readyz", ready)
	r.HEAD("/readyz", ready)

	ops, err := apispec.Operations()
	if err != nil {
		return nil, err
	}
	protected := gincommon.ProtectedMiddlewares(cfg.Gin)
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	// The service's own identity checks run first, so a refusal carries the
	// codes of §12.4; the platform's protected chain then builds its request
	// context for logging and propagation.
	internalChain := func(rt Route) []gin.HandlerFunc {
		chain := []gin.HandlerFunc{SystemIdentity(rt.Callers...), PathTenant("tenant_id", cfg.Log)}
		chain = append(chain, protected...)
		return append(chain, rt.Handlers...)
	}
	userChain := func(rt Route) []gin.HandlerFunc {
		chain := append([]gin.HandlerFunc{UserIdentity()}, protected...)
		if rt.FreshAuth {
			chain = append(chain, FreshAuthentication(cfg.FreshAuthMaxAge, now))
		}
		return append(chain, rt.Handlers...)
	}
	if err := register(r.Group(InternalPrefix), ops, cfg.DeployedPhase, cfg.Routes.Internal, internalChain); err != nil {
		return nil, err
	}
	if err := register(r.Group(UserPrefix), ops, cfg.DeployedPhase, cfg.Routes.User, userChain); err != nil {
		return nil, err
	}
	return r, nil
}

func NewWorkerRouter(cfg Config, beats []Heartbeat, maxAge time.Duration) *gin.Engine {
	if cfg.AppEnv != "dev" {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(gincommon.ObservabilityMiddlewares(cfg.Gin)...)
	live := healthz(beats, maxAge, time.Now)
	ready := readyz(cfg.DB, cfg.Info, cfg.ShuttingDown)
	r.GET("/healthz", live)
	r.GET("/readyz", ready)
	r.GET("/metrics", gin.WrapH(gincommon.MetricsHandler()))
	return r
}

func MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", gincommon.MetricsHandler())
	return mux
}
