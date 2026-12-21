package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
)

func TestHeld_HeldFromState_MapsNilWhenNullAndStateWhenSet(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   sqlcgen.NullTenderState
		want string
	}{
		{name: "null", in: sqlcgen.NullTenderState{}},
		{name: "set", in: sqlcgen.NullTenderState{TenderState: sqlcgen.TenderStateAssessing, Valid: true}, want: "assessing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := held(tc.in)
			if tc.want == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.want, string(*got))
		})
	}
}
