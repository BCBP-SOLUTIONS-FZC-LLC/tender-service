package authoring

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func TestWaiverReasonReadsATombstoneAsAbsent(t *testing.T) {
	cases := []struct {
		name  string
		plain []byte
		want  *string
	}{
		{name: "the tombstone an erasure writes", plain: lifecycle.Tombstone(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), uuid.New())},
		{name: "a reason", plain: []byte(`{"reason":"urgent"}`), want: func() *string { s := "urgent"; return &s }()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := WaiverReason(c.plain)

			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
	_, err := WaiverReason([]byte("not json"))
	require.Error(t, err)
}
