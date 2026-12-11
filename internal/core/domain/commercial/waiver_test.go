package commercial

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWaiverReasonRoundTrips(t *testing.T) {
	plain, err := SealReason("the Tender Owner is the only reviewer")
	require.NoError(t, err)

	got, err := OpenReason(plain)

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "the Tender Owner is the only reviewer", *got)
}

func TestWaiverReasonOfATombstoneIsAbsent(t *testing.T) {
	got, err := OpenReason([]byte(`{"erased_at":"2026-12-10T10:00:00Z","erasure_request_id":"0197a3c2-0000-7000-8000-000000000001"}`))

	require.NoError(t, err)
	assert.Equal(t, (*string)(nil), got, "an erased reason shows nothing (§7.3.24 step 9)")
}

func TestWaiverReasonOfUnreadableTextFails(t *testing.T) {
	_, err := OpenReason([]byte(`not json`))

	var syntax *json.SyntaxError
	assert.ErrorAs(t, err, &syntax)
}
