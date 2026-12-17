package http

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type Pinger interface {
	Ping(ctx context.Context) error
}

type PingFunc func(ctx context.Context) error

func (f PingFunc) Ping(ctx context.Context) error { return f(ctx) }

type Dependency struct {
	Name string
	Ping Pinger
}

const readyTimeout = time.Second

// readyz answers ready while the database answers and, when schema is set, holds a schema version the image supports.
func readyz(db, schema Pinger, info []Dependency, shuttingDown func() bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if shuttingDown != nil && shuttingDown() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "shutting_down"})
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), readyTimeout)
		defer cancel()

		// The peers are asked beside the database, so one that hangs takes none of its time.
		peers := make(chan map[string]string, 1)
		go func() { peers <- probeAll(ctx, info) }()
		dbErr := db.Ping(ctx)

		checks := gin.H{"database": status(dbErr)}
		failed := dbErr != nil
		if schema != nil && dbErr == nil {
			schemaErr := schema.Ping(ctx)
			checks["schema"] = status(schemaErr)
			failed = schemaErr != nil
		}
		infoResults := <-peers
		body := gin.H{"checks": checks, "info": infoResults}
		if failed {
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

type Heartbeat interface {
	Name() string
	LastTick() time.Time
}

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
