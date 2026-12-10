package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func TestCompleteNode(t *testing.T) {
	tenant, user, inst := uuid.New(), uuid.New(), uuid.New()
	e := engine(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/instances/"+inst.String()+"/nodes/Await%20Award/complete", r.URL.EscapedPath(), "the node key is percent-encoded")
		assert.Equal(t, user.String(), r.Header.Get("x-user-id"), "the recorder's identity")
		assert.Equal(t, "response-answer-r1", r.Header.Get("Idempotency-Key"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]any{"favourable": true}, body["variables"])
		w.WriteHeader(http.StatusAccepted)
	})
	caller := identity.Identity{TenantID: tenant, UserID: user}
	require.NoError(t, e.CompleteNode(context.Background(), caller, inst, "Await Award", map[string]any{"favourable": true}, "response-answer-r1"))

	refusing := engine(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"NOT_WAITING"}`))
	})
	err := refusing.CompleteNode(context.Background(), caller, inst, "Await", nil, "k")
	kind, ok := portlc.EngineErrorKindOf(err)
	require.True(t, ok)
	assert.Equal(t, portlc.EngineUnavailable, kind, "an answer the mapping does not name is an engine error the caller records")
}
