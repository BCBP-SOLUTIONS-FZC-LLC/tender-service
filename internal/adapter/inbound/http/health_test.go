package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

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
