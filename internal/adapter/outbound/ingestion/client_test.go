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
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestReindexCountsARefusalThatIsNotMapped(t *testing.T) {
	tests := []struct {
		status  int
		counted string
	}{
		{status: http.StatusBadRequest, counted: "400"},
		{status: http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) }))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("ingestion", tt.counted)
			}
			c := New(peer.New("ingestion", srv.URL, nil, peer.WithMetrics(m)), time.Second)

			e, ok := errcode.As(c.Reindex(context.Background(), uuid.New(), uuid.New()))
			require.True(t, ok)
			if tt.counted != "" {
				assert.Equal(t, errcode.InternalError, e.Code)
			} else {
				assert.Equal(t, errcode.IngestionRefused, e.Code)
			}
		})
	}
}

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
