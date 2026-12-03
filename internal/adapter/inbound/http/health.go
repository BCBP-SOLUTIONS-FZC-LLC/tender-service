package http

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Pinger answers whether a dependency is reachable.
type Pinger interface {
	Ping(ctx context.Context) error
}

// PingFunc adapts a function to Pinger.
type PingFunc func(ctx context.Context) error

// Ping calls f.
func (f PingFunc) Ping(ctx context.Context) error { return f(ctx) }

// Dependency is a peer reported on /readyz for information only (§17.2 rule 5).
type Dependency struct {
	Name string
	Ping Pinger
}

// readyTimeout bounds every readiness check (§17.2 rule 4).
const readyTimeout = time.Second

// readyz reports ready when the workload's first pool answers SELECT 1 within
// one second. The cache and every peer are reported as information and never
// gate readiness, so an outage of one does not remove every pod (§17.2 rules
// 4 and 5). A draining pod fails readiness first (§17.2 rule 8). The restore
// hold leaves readiness true, so callers get 503 SERVICE_RESTORING from the
// service rather than a connection failure (§17.2 rule 7).
func readyz(db Pinger, info []Dependency, shuttingDown func() bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if shuttingDown != nil && shuttingDown() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "shutting_down"})
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), readyTimeout)
		defer cancel()

		infoResults := probeAll(ctx, info)
		dbErr := db.Ping(ctx)

		body := gin.H{"checks": gin.H{"database": status(dbErr)}, "info": infoResults}
		if dbErr != nil {
			body["status"] = "unavailable"
			c.JSON(http.StatusServiceUnavailable, body)
			return
		}
		body["status"] = "ready"
		c.JSON(http.StatusOK, body)
	}
}

func probeAll(ctx context.Context, deps []Dependency) map[string]string {
	out := make(map[string]string, len(deps))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range deps {
		wg.Add(1)
		go func(d Dependency) {
			defer wg.Done()
			s := status(d.Ping.Ping(ctx))
			mu.Lock()
			out[d.Name] = s
			mu.Unlock()
		}(d)
	}
	wg.Wait()
	return out
}

func status(err error) string {
	if err != nil {
		return "unavailable"
	}
	return "ok"
}

// Heartbeat reports the age of a background loop's last tick.
type Heartbeat interface {
	Name() string
	LastTick() time.Time
}

// healthz is liveness only and checks no dependency (§17.2 rule 1). On the
// worker it also fails when a loop's last tick is older than maxAge (rule 2).
func healthz(beats []Heartbeat, maxAge time.Duration, now func() time.Time) gin.HandlerFunc {
	return func(c *gin.Context) {
		stale := []string{}
		for _, b := range beats {
			if now().Sub(b.LastTick()) > maxAge {
				stale = append(stale, b.Name())
			}
		}
		if len(stale) > 0 {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "stale", "loops": stale})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}
