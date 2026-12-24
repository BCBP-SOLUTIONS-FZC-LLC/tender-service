package documents

import "slices"

// ScanState is what the malware scan made of a file (LLD §3.4).
type ScanState string

const (
	ScanPending     ScanState = "pending"
	ScanClean       ScanState = "clean"
	ScanInfected    ScanState = "infected"
	ScanUnscannable ScanState = "unscannable"
	ScanFailed      ScanState = "failed"
)

// InitialScanState is the scan state a new document version is recorded in. It stays clean until the scan job of
// LLD §7.2.22 exists, because the encryption job takes clean versions only; that job's change sets it to pending.
const InitialScanState = ScanClean

var scanMoves = map[ScanState][]ScanState{
	ScanPending:     {ScanClean, ScanInfected, ScanUnscannable, ScanFailed},
	ScanClean:       {ScanInfected},
	ScanUnscannable: {ScanInfected},
	ScanFailed:      {ScanPending, ScanInfected},
}

// CanMoveTo reports whether the document_scan machine allows the move (LLD §3.4).
func (s ScanState) CanMoveTo(next ScanState) bool { return slices.Contains(scanMoves[s], next) }
