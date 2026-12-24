package documents

import (
	"slices"
	"time"

	"github.com/google/uuid"
)

// ScanState is what the malware scan made of a file (LLD §3.4).
type ScanState string

const (
	ScanPending     ScanState = "pending"
	ScanClean       ScanState = "clean"
	ScanInfected    ScanState = "infected"
	ScanUnscannable ScanState = "unscannable"
	ScanFailed      ScanState = "failed"
)

// InitialScanState is the scan state a new document version is recorded in (LLD §7.2.22 step 1).
const InitialScanState = ScanPending

var scanMoves = map[ScanState][]ScanState{
	ScanPending:     {ScanClean, ScanInfected, ScanUnscannable, ScanFailed},
	ScanClean:       {ScanInfected},
	ScanUnscannable: {ScanInfected},
	ScanFailed:      {ScanPending, ScanInfected},
}

// CanMoveTo reports whether the document_scan machine allows the move (LLD §3.4).
func (s ScanState) CanMoveTo(next ScanState) bool { return slices.Contains(scanMoves[s], next) }

// Blocked reports a file the scan closed for good or until a retry: nobody reads it (§7.2.22 step 11).
func (s ScanState) Blocked() bool {
	return s == ScanInfected || s == ScanUnscannable || s == ScanFailed
}

// Quarantine reasons the scan gives (§3.4).
const (
	ReasonMalwareFound      = "malware_found"
	ReasonEngineError       = "engine_error"
	ReasonObjectMissing     = "object_missing"
	ReasonStagingMismatch   = "staging_hash_mismatch"
	reasonVerdictHashDiffer = "hash_mismatch"
)

// ScanVerdict is one answer of the Document Scan Service about a stored version (§16.14).
type ScanVerdict struct {
	RequestID       uuid.UUID
	ObjectKey       string
	ObjectVersionID string
	SHA256          string
	State           ScanState
	Reason          string
	Threats         []string
	Engine          string
	ScannedAt       time.Time
}

// maxThreats is the bound of §3.4 on the stored threat names.
const maxThreats = 20

// StoredThreats is the threat names an infected version keeps.
func (v ScanVerdict) StoredThreats() []string {
	if v.State != ScanInfected {
		return nil
	}
	return v.Threats[:min(len(v.Threats), maxThreats)]
}

// Retried reports a `failed` answer that costs an attempt and is asked again (§7.2.22 step 7).
func (v ScanVerdict) Retried() bool {
	return v.State == ScanFailed && v.Reason != ReasonObjectMissing && v.Reason != reasonVerdictHashDiffer
}

// QuarantineReason is the reason a version blocked by this answer is quarantined with (§3.4).
func (v ScanVerdict) QuarantineReason() string {
	switch {
	case v.State == ScanInfected:
		return ReasonMalwareFound
	case v.State == ScanUnscannable:
		return v.Reason
	case v.Reason == reasonVerdictHashDiffer:
		return ReasonStagingMismatch
	case v.Reason == ReasonObjectMissing:
		return ReasonObjectMissing
	}
	return ReasonEngineError
}

// ScanRequestRecord is one attempt kept in scan_request (§3.4).
type ScanRequestRecord struct {
	RequestID       uuid.UUID
	TargetKind      string
	TargetID        uuid.UUID
	ObjectKey       string
	ObjectVersionID string
	ContentHash     string
}

// Matches reports whether an answer is about the object and bytes this request named (§7.2.22 step 6).
func (r ScanRequestRecord) Matches(v ScanVerdict) bool {
	return r.RequestID == v.RequestID && r.ObjectKey == v.ObjectKey && r.ObjectVersionID == v.ObjectVersionID &&
		(v.SHA256 == "" || v.SHA256 == r.ContentHash)
}

// Scan targets (§3.4).
const (
	TargetDocumentVersion = "document_version"
	TargetContentVersion  = "content_version"
)
