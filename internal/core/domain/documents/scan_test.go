package documents

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// §7.2.22 steps 6 to 9: what an answer means for a file.
func TestScanVerdictMeaning(t *testing.T) {
	for name, c := range map[string]struct {
		v       ScanVerdict
		reason  string
		retried bool
	}{
		"infected":        {ScanVerdict{State: ScanInfected}, ReasonMalwareFound, false},
		"unscannable":     {ScanVerdict{State: ScanUnscannable, Reason: "too_large"}, "too_large", false},
		"hash mismatch":   {ScanVerdict{State: ScanFailed, Reason: "hash_mismatch"}, ReasonStagingMismatch, false},
		"object missing":  {ScanVerdict{State: ScanFailed, Reason: ReasonObjectMissing}, ReasonObjectMissing, false},
		"an engine error": {ScanVerdict{State: ScanFailed, Reason: "timeout"}, ReasonEngineError, true},
	} {
		assert.Equal(t, c.reason, c.v.QuarantineReason(), name)
		assert.Equal(t, c.retried, c.v.Retried(), name)
		assert.Equal(t, c.v.State != ScanClean, c.v.State.Blocked(), name)
	}
	assert.False(t, ScanClean.Blocked())
	assert.False(t, ScanPending.Blocked())

	threats := make([]string, maxThreats+1)
	assert.Len(t, ScanVerdict{State: ScanInfected, Threats: threats}.StoredThreats(), maxThreats)
	assert.Empty(t, ScanVerdict{State: ScanClean, Threats: threats}.StoredThreats())

	id := uuid.New()
	r := ScanRequestRecord{RequestID: id, ObjectKey: "k", ObjectVersionID: "1", ContentHash: "h"}
	assert.True(t, r.Matches(ScanVerdict{RequestID: id, ObjectKey: "k", ObjectVersionID: "1"}), "an answer may omit the hash")
	assert.False(t, r.Matches(ScanVerdict{RequestID: id, ObjectKey: "k", ObjectVersionID: "1", SHA256: "other"}))
}

// §7.2.22 step 11: only a clean encrypted version is opened, and a blocked one is told apart from a waiting one.
func TestReadableGate(t *testing.T) {
	wrapped, mismatch := "k", ReasonStagingMismatch
	assert.Equal(t, ScanGateOpen, Version{ScanState: ScanClean, WrappedDataKey: &wrapped}.Readable())
	assert.Equal(t, ScanGatePending, Version{ScanState: ScanClean}.Readable())
	assert.Equal(t, ScanGatePending, Version{ScanState: ScanPending, WrappedDataKey: &wrapped}.Readable())
	assert.Equal(t, ScanGateBlocked, Version{ScanState: ScanInfected, WrappedDataKey: &wrapped}.Readable())
	assert.Equal(t, ScanGateBlocked, Version{ScanState: ScanClean, QuarantineReason: &mismatch}.Readable())
}

func TestScanStateMoves(t *testing.T) {
	states := []ScanState{ScanPending, ScanClean, ScanInfected, ScanUnscannable, ScanFailed}
	allowed := map[ScanState][]ScanState{
		ScanPending:     {ScanClean, ScanInfected, ScanUnscannable, ScanFailed},
		ScanClean:       {ScanInfected},
		ScanUnscannable: {ScanInfected},
		ScanFailed:      {ScanPending, ScanInfected},
	}
	for _, from := range states {
		for _, to := range states {
			assert.Equal(t, slices.Contains(allowed[from], to), from.CanMoveTo(to), "%s to %s", from, to)
		}
	}
}
