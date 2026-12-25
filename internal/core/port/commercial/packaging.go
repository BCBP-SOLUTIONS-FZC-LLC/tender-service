package commercial

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// RulesInForce is the two rule sets a Tender can have, as stored: its own and its client's (§2.13.9 items 1 to 3).
type RulesInForce struct {
	Tender []byte
	Client []byte
}

// SourceArtifact is a sealed artifact a package may hold, read from its row (§7.4.26 step 1).
type SourceArtifact struct {
	ID              uuid.UUID
	DeliverableKey  string
	Title           string
	SealedObjectKey string
	SealedHash      string
}

// SourceNative is the content version of a native-file Deliverable a package may hold.
type SourceNative struct {
	ID             uuid.UUID
	DeliverableKey string
	Title          string
	ObjectKey      string
	ContentHash    string
	FileName       string
	Stored         envelope.StoredFile
}

// PackageRef is a package the packaging job claimed.
type PackageRef struct {
	TenantID uuid.UUID
	ID       uuid.UUID
}

// PackageCursor is the position after the last package of a page (§5.2.4.6.4).
type PackageCursor struct {
	At time.Time
	ID uuid.UUID
}

// Assembled is what the job's transaction records on a package (§7.4.26 step 8).
type Assembled struct {
	Manifest    []commercial.ManifestEntry
	Checks      []commercial.Check
	Failed      int
	ObjectKey   string
	PackageHash string
	SizeBytes   int64
}

// PackageStore holds the Client Packaging rows. A Tender or a package no row names answers commercial.ErrNotFound and
// commercial.ErrPackageNotFound.
type PackageStore interface {
	// Rules reads the Tender's rule set and its client's.
	Rules(ctx context.Context, tenantID, tenderID uuid.UUID) (RulesInForce, error)
	// SetRules replaces the Tender's rule set, or clears it when rules is nil, when the Tender is still at version. A
	// version that differs answers commercial.ErrNotFound. It answers the new version.
	SetRules(ctx context.Context, tenantID, tenderID uuid.UUID, version int64, rules []byte) (int64, error)
	// Supersede moves the live package of the kind and envelope that no Submission record names to superseded.
	Supersede(ctx context.Context, tenantID, tenderID uuid.UUID, kind string, envelope *string) error
	Insert(ctx context.Context, p commercial.SubmissionPackage) (commercial.SubmissionPackage, error)
	// List reads a page of the Tender's packages, newest first, with no manifest and no checks.
	List(ctx context.Context, tenantID, tenderID uuid.UUID, after *PackageCursor, limit int) ([]commercial.SubmissionPackage, error)
	Get(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (commercial.SubmissionPackage, error)
	// Package reads a package by its id alone, for the job and the Submission record check.
	Package(ctx context.Context, tenantID, packageID uuid.UUID) (commercial.SubmissionPackage, error)
	// Claim moves the next attempt of up to limit due packages forward by the lease and names them.
	Claim(ctx context.Context, lease time.Duration, limit int) ([]PackageRef, error)
	// Sources reads the rows of the named artifacts and content versions that are the Tender's.
	Sources(ctx context.Context, tenantID, tenderID uuid.UUID, artifactIDs, nativeIDs []uuid.UUID) ([]SourceArtifact, []SourceNative, error)
	// ClientReference reads the Tender's reference of the client, empty when it has none.
	ClientReference(ctx context.Context, tenantID, tenderID uuid.UUID) (string, error)
	// RecordAssembled moves an assembling package to assembled; false when the package is no longer assembling.
	RecordAssembled(ctx context.Context, tenantID, packageID uuid.UUID, a Assembled) (bool, error)
	// RecordAttemptFailed counts a failed attempt and sets the next one. With giveUp the package moves to failed with the
	// reason. It answers the state after the write, empty when the package is no longer assembling.
	RecordAttemptFailed(ctx context.Context, tenantID, packageID uuid.UUID, next time.Time, giveUp bool, reason string) (string, error)
	// NativeVersionsOK lists the ids of the content versions that are the current version of an approved native-file
	// Deliverable of the Tender (§7.4.25 step 4).
	NativeVersionsOK(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// UncleanFileStates lists the scan states of the files that are not clean among the content versions, and among
	// those the artifacts were made from (§7.3.7 step 16).
	UncleanFileStates(ctx context.Context, tenantID uuid.UUID, artifactIDs, nativeIDs []uuid.UUID) ([]string, error)
}

// PackageReader reads a package for the Submission record that names it (§7.4.15 step 9).
type PackageReader interface {
	OfferPackage(ctx context.Context, tenantID, packageID uuid.UUID) (OfferPackage, error)
}

// ErrPackageNotFound is a package that no row names.
var ErrPackageNotFound = commercial.ErrPackageNotFound

// OfferPackage is what recording a main or revised offer reads of its submission package (§7.4.15 steps 9, 13 and 20).
type OfferPackage struct {
	ID          uuid.UUID
	TenderID    uuid.UUID
	Kind        string
	Envelope    *string
	ArtifactIDs []uuid.UUID
	Assembled   bool
	Failed      int
	Hash        string
	RulesHash   string
	// ObjectKeys are the archive and the converted files, the objects the record locks.
	ObjectKeys []string
}

// PackageRequestChecks checks what a package request names against the Sealing module's rules for a main or revised
// offer (§7.4.25 step 4, §7.4.15 steps 6, 8 and 11).
type PackageRequestChecks interface {
	CheckPackageRequest(ctx context.Context, t lifecycle.Tender, kind string, envelope *string, artifactIDs []uuid.UUID) error
}

// KeyInfoReader reads the latest Key Tender Information version of a Tender with its decrypted fields. A Tender with
// no version answers documents.ErrNotFound.
type KeyInfoReader interface {
	LatestKeyInformation(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, documents.KeyInformation, error)
}

// NativeFiles reads the bytes of a native-file content version from the document bucket (§7.4.26 step 1).
type NativeFiles interface {
	Get(ctx context.Context, key, versionID string) (io.ReadCloser, error)
}

// Conversion refusals. A file's own fault is a failed check on that file; an unavailable converter is not.
var (
	ErrConversionFailed     = errors.New("the converter could not convert the file")
	ErrConversionTooLarge   = errors.New("the file is larger than the converter accepts")
	ErrConversionTimeout    = errors.New("the conversion ran past its time limit")
	ErrConversionInvalid    = errors.New("the converted file failed its PDF/A validation")
	ErrConverterUnavailable = errors.New("the converter is unavailable")
)

// Converter turns a file into PDF or PDF/A-2b in the separate converter pod (§7.4.26 step 4). The format is
// commercial.FormatPDF or commercial.FormatPDFA.
type Converter interface {
	Convert(ctx context.Context, name string, body []byte, format string) ([]byte, error)
}
