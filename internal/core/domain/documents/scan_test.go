package documents

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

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
