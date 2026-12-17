package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyzHead_NotReady_Returns503WithNoBody(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		db       Pinger
		shutting func() bool
	}{
		{name: "shutting down", db: okPing(), shutting: func() bool { return true }},
		{name: "database failing", db: downPing()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(newTestRouter(t, tc.db, Routes{}, tc.shutting))
			defer srv.Close()
			resp, err := srv.Client().Head(srv.URL + "/readyz")
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			assert.Empty(t, body, "a HEAD response carries no body")
		})
	}
}

func TestReadyzHoldsBackAPodOnAnUnsupportedSchema(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		schema Pinger
		code   int
		checks map[string]any
	}{
		{name: "supported schema", schema: okPing(), code: http.StatusOK, checks: map[string]any{"database": "ok", "schema": "ok"}},
		{name: "unsupported schema", schema: downPing(), code: http.StatusServiceUnavailable, checks: map[string]any{"database": "ok", "schema": "unavailable"}},
		{name: "no schema check", schema: nil, code: http.StatusOK, checks: map[string]any{"database": "ok"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := gin.New()
			r.GET("/readyz", readyz(okPing(), tc.schema, nil, nil))
			w := serve(r, http.MethodGet, "/readyz")
			assert.Equal(t, tc.code, w.Code)
			var body struct {
				Checks map[string]any `json:"checks"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, tc.checks, body.Checks)
		})
	}
}

func TestReadyzStaysReadyWhileAPeerHangs(t *testing.T) {
	t.Parallel()
	hangs := PingFunc(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	answers := PingFunc(func(ctx context.Context) error { return ctx.Err() })
	r := gin.New()
	r.GET("/readyz", readyz(answers, answers, []Dependency{{Name: "cache", Ping: hangs}}, nil))

	w := serve(r, http.MethodGet, "/readyz")

	assert.Equal(t, http.StatusOK, w.Code, "the hanging peer used up the database's time (LLD §17.2 rule 5)")
	assert.Contains(t, w.Body.String(), `"cache":"unavailable"`)
}

func TestReadyzSkipsTheSchemaCheckWhenTheDatabaseIsDown(t *testing.T) {
	t.Parallel()
	r := gin.New()
	r.GET("/readyz", readyz(downPing(), PingFunc(func(context.Context) error { t.Error("the schema was read"); return nil }), nil, nil))
	w := serve(r, http.MethodGet, "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}
