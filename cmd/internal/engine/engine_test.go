package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

// The client counts a refusal no mapping covers under the dependency name of LLD §13.1.
func TestClientCountsUnmappedAnswersAsWorkflowExecution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errorCode":"BAD_QUERY"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("workflow-execution", "BAD_QUERY")
	cfg := &config.Config{Peers: map[string]config.Peer{
		"WORKFLOW_EXECUTION": {BaseURL: srv.URL, Timeouts: map[string]time.Duration{"": time.Second}},
	}}

	_, err := Client(cfg, m).Instance(context.Background(), uuid.New(), uuid.New())
	assert.Error(t, err)
}
