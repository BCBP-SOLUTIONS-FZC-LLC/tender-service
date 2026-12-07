package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestRevokeAnswersAnOpenStepReadFailureByItsKind(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{name: "the service's rights at the engine are refused", err: &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, want: errcode.InternalError},
		{name: "a refusal the table does not name", err: &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "BAD_QUERY"}, want: errcode.InternalError},
		{name: "an outage", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, want: errcode.WorkflowEngineUnavailable},
		{name: "a failure that is no engine answer", err: errors.New("connection refused"), want: errcode.WorkflowEngineUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, engine := lifecyclemocks.NewMockStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
			id := admin()
			tender, user := uuid.New(), uuid.New()
			store.EXPECT().Get(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{ID: tender, TenantID: id.TenantID, Restricted: true}, nil)
			engine.EXPECT().OpenSteps(gomock.Any(), id, nil, &user).Return(nil, tc.err)
			svc := NewGrants(GrantDeps{Store: store, Engine: engine})

			_, err := svc.Revoke(context.Background(), id, &write.Key{Value: "k", Fingerprint: "f"}, tender, user)
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.want, e.Code, "a failed read changes nothing")
		})
	}
}
