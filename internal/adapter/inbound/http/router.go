// Package http is the inbound HTTP adapter: the router with the platform
// middleware chains, the probes, the problem rendering and the route table
// of each module.
package http

import (
	"context"
	"net/http"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	UserPrefix     = "/api/v1"
	InternalPrefix = "/api/v1/internal"
	PublicPrefix   = "/api/v1/public"
)

type Routes struct {
	User     []Route
	Internal []Route
	// Public routes carry no session; the holder of a link token calls them (§5.2.1.14.3).
	Public []Route
}

type Config struct {
	Gin             gincommon.Config
	AppEnv          string
	DeployedPhase   int
	RequestDeadline time.Duration
	// SealingDeadline bounds the routes marked Sealing (§12.10). Zero leaves them the request deadline.
	SealingDeadline time.Duration
	DB              Pinger
	// Schema fails readiness while the applied schema version is not one the image supports (§17.2 rule 6). Nil skips it.
	Schema          Pinger
	Info            []Dependency
	ShuttingDown    func() bool
	Routes          Routes
	FreshAuthMaxAge time.Duration
	// RestoreHold answers every route but the probes with 503 SERVICE_RESTORING (§20.3 rule 3).
	RestoreHold bool
	Now         func() time.Time
	Log         port.Logger
	// Metrics counts the security events of §12.16 rule 9. Nil counts nothing.
	Metrics port.Metrics
}

func ginDebug(env string) bool { return env == "dev" || env == "local" }

func NewRouter(cfg Config) (*gin.Engine, error) {
	if !ginDebug(cfg.AppEnv) {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.UseRawPath = true
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false
	r.HandleMethodNotAllowed = true

	cfg.Gin.RequestTimeout = cfg.RequestDeadline
	r.Use(gincommon.ObservabilityMiddlewares(cfg.Gin)...)

	ready := readyz(cfg.DB, cfg.Schema, cfg.Info, cfg.ShuttingDown)
	live := gincommon.HealthHandler()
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

	metrics := cfg.Metrics
	if metrics == nil {
		metrics = port.NopMetrics{}
	}
	// The service's own identity checks run first, so a refusal carries the
	// codes of §12.4; the platform's protected chain then builds its request
	// context for logging and propagation.
	internalChain := func(rt Route) []gin.HandlerFunc {
		if rt.CrossTenant {
			// The platform's protected chain requires x-tenant-id, which a route of no tenant neither requires nor reads,
			// so it is left out as on a public route; the observability chain still runs (§5.2.1.12.8).
			chain := []gin.HandlerFunc{securityEvents(metrics), restoreHold(cfg.RestoreHold), CrossTenantSystemIdentity(rt.SystemUser(), rt.Callers...)}
			return append(chain, rt.Handlers...)
		}
		chain := []gin.HandlerFunc{securityEvents(metrics), restoreHold(cfg.RestoreHold), SystemIdentity(rt.SystemUser(), rt.Callers...), PathTenant("tenant_id", cfg.Log)}
		chain = append(chain, protected...)
		return append(chain, rt.Handlers...)
	}
	userChain := func(rt Route) []gin.HandlerFunc {
		chain := append([]gin.HandlerFunc{securityEvents(metrics), restoreHold(cfg.RestoreHold), UserIdentity()}, protected...)
		if rt.FreshAuth {
			chain = append(chain, FreshAuthentication(cfg.FreshAuthMaxAge, now))
		}
		if rt.Sealing && cfg.SealingDeadline > 0 {
			chain = append([]gin.HandlerFunc{deadline(cfg.SealingDeadline)}, chain...)
		}
		return append(chain, rt.Handlers...)
	}
	if err := register(r.Group(InternalPrefix), ops, cfg.DeployedPhase, cfg.Routes.Internal, internalChain); err != nil {
		return nil, err
	}
	// A public route has no identity headers, so the platform's protected chain, which requires them, is left out.
	publicChain := func(rt Route) []gin.HandlerFunc {
		return append([]gin.HandlerFunc{securityEvents(metrics), restoreHold(cfg.RestoreHold)}, rt.Handlers...)
	}
	if err := register(r.Group(PublicPrefix), ops, cfg.DeployedPhase, cfg.Routes.Public, publicChain); err != nil {
		return nil, err
	}
	if err := register(r.Group(UserPrefix), ops, cfg.DeployedPhase, cfg.Routes.User, userChain); err != nil {
		return nil, err
	}
	return r, nil
}

// securityEvents counts, once the chain has answered, a refusal that is a security event of §12.16 rule 9, whichever
// layer refused it.
func securityEvents(m port.Metrics) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if code, ok := c.Get(refusalKey); ok {
			if event, ok := securityEventOf[code.(string)]; ok {
				m.SecurityEvent(event)
			}
		}
	}
}

// deadline shortens the request context; the peer call that runs out answers as its peer does (§12.10).
func deadline(d time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), d)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// restoreRetryAfter is the delay a refused caller is told to wait; the hold ends when an operator clears it.
const restoreRetryAfter = 30 * time.Second

// restoreHold refuses the request before any identity check, so every caller gets the same answer (§20.3 rule 3).
func restoreHold(held bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !held {
			return
		}
		AbortWithError(c, errcode.New(errcode.ServiceRestoring, "The service is restoring after a database restore and refuses requests until the hold is lifted.").
			WithRetryAfter(restoreRetryAfter))
	}
}

func NewWorkerRouter(cfg Config, beats []Heartbeat, maxAge time.Duration) *gin.Engine {
	if !ginDebug(cfg.AppEnv) {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(gincommon.ObservabilityMiddlewares(cfg.Gin)...)
	live := healthz(beats, maxAge, time.Now)
	ready := readyz(cfg.DB, cfg.Schema, cfg.Info, cfg.ShuttingDown)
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
