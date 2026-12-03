package ingestion

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestReindex(t *testing.T) {
	version := uuid.New()
	status := http.StatusAccepted
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "/internal/reindex/"+version.String(), r.URL.Path)
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := New(peer.New("ingestion", srv.URL, nil), time.Second)
	require.NoError(t, c.Reindex(context.Background(), uuid.New(), version))

	for code, want := range map[int]errcode.Code{http.StatusConflict: errcode.IngestionRefused, http.StatusServiceUnavailable: errcode.IngestionUnavailable} {
		status, calls = code, 0
		err := c.Reindex(context.Background(), uuid.New(), version)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, want, e.Code)
		assert.Equal(t, 1, calls, "the re-index is not retried")
	}
}
