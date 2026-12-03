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
)

const (
	userPrefix     = "/api/v1"
	internalPrefix = "/api/v1/internal"
)

// Routes are the routes of every module, split by caller class.
type Routes struct {
	// User routes sit under /api/v1 and are reached through the gateway.
	User []Route
	// Internal routes sit under /api/v1/internal and are reached over the mesh.
	Internal []Route
}

// Config builds the API router.
type Config struct {
	Gin             gincommon.Config
	AppEnv          string
	DeployedPhase   int
	RequestDeadline time.Duration
	// DB is the workload's first pool; it alone gates readiness.
	DB           Pinger
	Info         []Dependency
	ShuttingDown func() bool
	Routes       Routes
	// FreshAuthMaxAge is FRESH_AUTH_MAX_AGE_SECONDS (§12.8 rule 5).
	FreshAuthMaxAge time.Duration
	// Now is the clock of the freshness check; nil means time.Now.
	Now func() time.Time
}

// NewRouter returns the API router: the observability chain on every route,
// the probes outside the protected chain, and the protected chain on every
// user and internal route under /api (§17.1.1 rule 2).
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
		chain := []gin.HandlerFunc{SystemIdentity(rt.Callers...), PathTenant("tenant_id")}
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
	if err := register(r.Group(internalPrefix), ops, cfg.DeployedPhase, cfg.Routes.Internal, internalChain); err != nil {
		return nil, err
	}
	if err := register(r.Group(userPrefix), ops, cfg.DeployedPhase, cfg.Routes.User, userChain); err != nil {
		return nil, err
	}
	return r, nil
}

// NewWorkerRouter serves the worker's health on its metrics port: liveness
// with the loop heartbeats, readiness on the loop pool, and /metrics. The
// worker serves no user or internal route (§17.6).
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

// MetricsHandler serves /metrics on the API's metrics port (§17.6).
func MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", gincommon.MetricsHandler())
	return mux
}
