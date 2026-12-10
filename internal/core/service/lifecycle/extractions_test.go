package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestExtractionTriggerAllowed(t *testing.T) {
	cases := []struct {
		name string
		ent  port.Entitlements
		err  error
		want bool
	}{
		{name: "an active tenant", ent: port.Entitlements{State: "active"}, want: true},
		{name: "a read-only tenant", ent: port.Entitlements{State: "read_only"}, want: false},
		{name: "a suspended tenant", ent: port.Entitlements{State: "suspended"}, want: false},
		{name: "an entitlements outage allows the request", err: errors.New("unavailable"), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ent := mocks.NewMockEntitlementSource(gomock.NewController(t))
			tenant := uuid.New()
			ent.EXPECT().Get(gomock.Any(), tenant).Return(tc.ent, tc.err)

			assert.Equal(t, tc.want, NewExtractionTrigger(nil, ent, time.Minute).Allowed(context.Background(), tenant))
		})
	}
}
