package sealing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

const (
	restoreJob = "restore_reconciliation"
	// restoreListed bounds the objects one report names.
	restoreListed = 50
	// issueLookback starts the Audit Log read before the restore point, because an event's time is set before the
	// transaction that writes it commits.
	issueLookback = 5 * time.Minute

	auditSubmissionIssued = "tender.submission.issued"
)

// RestoreDeps are what the reconciliation of sealed objects after a database restore uses (LLD §20.6).
type RestoreDeps struct {
	Tx          port.Transactor
	Store       portseal.RestoreStore
	Submissions portseal.SubmissionStore
	Sealed      port.SealedObjects
	Listing     port.SealedListing
	RecordKeys  port.RecordKeys
	Evidence    port.EvidenceLog
	// Audit confirms which Submission records were issued.
	Audit portlc.AuditLog
	// Metrics counts a tampered object read; nil counts nothing.
	Metrics port.Metrics
}

// RestoreObjects finds the sealed objects of a tenant written after the restore point that have no row. It recreates a
// Submission record from its sealed record when the Audit Log holds its issue: a Submission refused after sealing leaves
// the same object. An artifact's object holds neither its Deliverable nor its rendered file, so the artifact is listed.
type RestoreObjects struct {
	d       RestoreDeps
	now     func() time.Time
	newID   func() uuid.UUID
	listCap int
}

var _ portlc.SealedRecoverer = (*RestoreObjects)(nil)

func NewRestoreObjects(d RestoreDeps) *RestoreObjects {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &RestoreObjects{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }, listCap: restoreListed}
}

// restoredRecord is the part of a sealed Submission record that the row is rebuilt from (§7.4.15 step 13).
type restoredRecord struct {
	TenantID     uuid.UUID  `json:"tenant_id"`
	TenderID     uuid.UUID  `json:"tender_id"`
	SubmissionID uuid.UUID  `json:"submission_id"`
	Kind         string     `json:"kind"`
	Channel      string     `json:"channel"`
	SentAt       time.Time  `json:"sent_at"`
	IssuerID     uuid.UUID  `json:"issuer_id"`
	Envelope     *string    `json:"envelope"`
	GroupID      *uuid.UUID `json:"submission_group_id"`
	Corrects     *uuid.UUID `json:"corrects_submission_id"`
	// Source is stated by a connector record only.
	Source      string     `json:"source"`
	PackageID   *uuid.UUID `json:"submission_package_id"`
	PackageHash *string    `json:"submission_package_hash"`
	Artifacts   []struct {
		ID uuid.UUID `json:"artifact_id"`
	} `json:"artifacts"`
	Proof *struct {
		ID   uuid.UUID `json:"document_version_id"`
		Kind *string   `json:"kind"`
	} `json:"proof_of_delivery"`
	About *struct {
		ID uuid.UUID `json:"document_version_id"`
	} `json:"about_document"`
}

// candidate is an object newer than the restore point, with the id its key names.
type candidate struct {
	id  uuid.UUID
	key string
}

func (r *RestoreObjects) RecoverSealed(ctx context.Context, tenantID uuid.UUID, since time.Time) (portlc.SealedRecovery, error) {
	var out portlc.SealedRecovery
	found := func(key, reason string) {
		out.NotRecreated++
		if len(out.Listed) < r.listCap {
			out.Listed = append(out.Listed, portlc.UnrecreatedObject{Key: key, Reason: reason})
		}
	}
	artifacts, err := r.newerThan(ctx, tenantID, since, "artifacts/", func(id uuid.UUID) string { return sealing.SealedKey(tenantID, id) })
	if err != nil {
		return out, err
	}
	for _, c := range artifacts {
		known, err := r.rowExists(ctx, tenantID, sealing.TableArtifact, c.id)
		if err != nil {
			return out, err
		}
		if !known {
			found(c.key, "an artifact's object names its approver, task and Tender but not its Deliverable, rendered file or source versions")
		}
	}
	records, err := r.newerThan(ctx, tenantID, since, "submissions/", func(id uuid.UUID) string {
		return "tenants/" + tenantID.String() + "/submissions/" + id.String() + "/record.json"
	})
	if err != nil {
		return out, err
	}
	var issued map[uuid.UUID]string
	for _, c := range records {
		known, err := r.rowExists(ctx, tenantID, sealing.TableSubmission, c.id)
		if err != nil {
			return out, err
		}
		if known {
			continue
		}
		rec, reason, err := r.read(ctx, tenantID, c)
		if err != nil {
			return out, err
		}
		if rec == nil {
			if reason != "" {
				found(c.key, reason)
			}
			continue
		}
		if issued == nil {
			if issued, err = r.issued(ctx, tenantID, since); err != nil {
				return out, err
			}
		}
		if issued[rec.ID] != rec.SealedHash {
			found(c.key, "the Audit Log holds no issue of the record, so the Submission was refused after sealing or its event has not arrived yet")
			continue
		}
		reason, err = r.recreate(ctx, tenantID, *rec)
		if err != nil {
			return out, err
		}
		if reason != "" {
			found(c.key, reason)
			continue
		}
		out.Recreated++
	}
	return out, nil
}

// issued reads the sealed hash of every Submission the Audit Log holds as issued since the restore point. An entry that
// cannot be read confirms nothing.
func (r *RestoreObjects) issued(ctx context.Context, tenantID uuid.UUID, since time.Time) (map[uuid.UUID]string, error) {
	entries, err := r.d.Audit.TenantEntries(ctx, tenantID, since.Add(-issueLookback), []string{auditSubmissionIssued})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(entries))
	for _, e := range entries {
		var p struct {
			SubmissionID uuid.UUID `json:"submission_id"`
			SealedHash   string    `json:"sealed_hash"`
		}
		if json.Unmarshal(e.Metadata, &p) == nil {
			out[p.SubmissionID] = p.SealedHash
		}
	}
	return out, nil
}

// rowExists reads under the tenant's row-level security, which the store's pool applies to a transaction of the tenant.
func (r *RestoreObjects) rowExists(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID) (known bool, err error) {
	err = r.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) (err error) {
		known, err = r.d.Store.SealedRowExists(ctx, tenantID, table, id)
		return err
	})
	return known, err
}

// newerThan lists the objects under a prefix of the tenant that were written after the restore point and whose key is
// the one an object of that id has. An artifact's native file beside its sealed one is not a second object.
func (r *RestoreObjects) newerThan(ctx context.Context, tenantID uuid.UUID, since time.Time, prefix string, keyOf func(uuid.UUID) string) ([]candidate, error) {
	var out []candidate
	err := r.d.Listing.ListSealed(ctx, "tenants/"+tenantID.String()+"/"+prefix, func(o port.SealedObject) error {
		id, ok := objectID(o.Key, tenantID, prefix)
		if ok && o.ModifiedAt.After(since) && o.Key == keyOf(id) {
			out = append(out, candidate{id: id, key: o.Key})
		}
		return nil
	})
	return out, err
}

// read rebuilds the row of one sealed object. A reason answers an object that is found and left, and no row with no
// reason an object that is gone since the listing.
func (r *RestoreObjects) read(ctx context.Context, tenantID uuid.UUID, c candidate) (*sealing.Submission, string, error) {
	body, meta, err := r.d.Sealed.GetSealed(ctx, c.key)
	if errors.Is(err, port.ErrObjectMissing) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	plain, reason, err := r.open(ctx, tenantID, c.id, body, meta)
	if err != nil {
		return nil, "", err
	}
	if reason != "" {
		return nil, reason, nil
	}
	rec, reason := restoredSubmission(tenantID, c, plain, meta)
	if reason != "" {
		return nil, reason, nil
	}
	return &rec, "", nil
}

// recreate writes the record with its evidence entry. A reason answers a record that names rows the restore lost.
func (r *RestoreObjects) recreate(ctx context.Context, tenantID uuid.UUID, rec sealing.Submission) (reason string, err error) {
	err = r.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		reason = ""
		missing, err := r.d.Store.MissingSubmissionReferences(ctx, rec)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			reason = "the record names rows the database no longer holds: " + strings.Join(missing, ", ")
			return nil
		}
		if err := r.d.Submissions.InsertSubmission(ctx, rec); err != nil {
			return err
		}
		facts := map[string]any{"submission_id": rec.ID, "kind": string(rec.Kind), "channel": rec.Channel, "sent_at": rec.SentAt.UTC().Format(time.RFC3339Nano),
			"sealed_hash": rec.SealedHash, "seal_key_version": rec.SealKeyVersion}
		if rec.Envelope != nil {
			facts["envelope"], facts["submission_group_id"] = *rec.Envelope, *rec.GroupID
		}
		_, err = r.d.Evidence.Append(ctx, evidence.Draft{
			ID: r.newID(), TenantID: tenantID, ChainKey: rec.TenderID, OccurredAt: r.now(), EntryType: sealing.EntrySubmissionRecorded,
			Actor: evidence.JobActor(restoreJob), Payload: facts,
		})
		return err
	})
	return reason, err
}

// open decrypts the sealed record with the data key its metadata wraps and checks it against the hash the metadata keeps.
// A reason answers a key or an object that is refused or damaged; a key service that cannot answer is an error.
func (r *RestoreObjects) open(ctx context.Context, tenantID, id uuid.UUID, body []byte, meta map[string]string) ([]byte, string, error) {
	key, err := r.d.RecordKeys.UnwrapRecordsDataKey(ctx, tenantID, sealing.TableSubmission, id, meta[metaWrappedKey])
	if keyRefused(err) {
		return nil, "the data key of the object cannot be opened: " + err.Error(), nil
	}
	if err != nil {
		return nil, "", err
	}
	defer key.Close()
	plain, err := io.ReadAll(envelope.NewDecryptReader(key, envelope.PlainSize(int64(len(body))), bytes.NewReader(body)))
	if err != nil {
		_ = port.CountTampered(r.d.Metrics, err)
		return nil, "the object cannot be decrypted: " + err.Error(), nil
	}
	sum := sha256.Sum256(plain)
	if hex.EncodeToString(sum[:]) != meta[metaSealedHash] {
		return nil, "the hash in the object's metadata does not match the object", nil
	}
	return plain, "", nil
}

// keyRefused answers a failure that another run would meet again: it is about this wrapped key, not the key service.
func keyRefused(err error) bool {
	return errors.Is(err, encerr.ErrKeyMissing) || errors.Is(err, encerr.ErrContextMismatch) ||
		errors.Is(err, encerr.ErrTampered) || errors.Is(err, encerr.ErrInvalidInput)
}

// restoredSubmission reads the row from the sealed record and the object's metadata. A reason answers a record that lacks
// what the row needs: the Submission records that name the record they revise or their Package carry neither in the sealed
// record.
func restoredSubmission(tenantID uuid.UUID, c candidate, plain []byte, meta map[string]string) (sealing.Submission, string) {
	var obj sealedObject
	var rec restoredRecord
	if err := json.Unmarshal(plain, &obj); err != nil {
		return sealing.Submission{}, "the sealed object is not a sealed record"
	}
	if err := json.Unmarshal(obj.Record, &rec); err != nil {
		return sealing.Submission{}, "the sealed record cannot be read"
	}
	if rec.SubmissionID != c.id || rec.TenantID != tenantID {
		return sealing.Submission{}, "the sealed record names another record or tenant than its key"
	}
	kind := sealing.SubmissionKind(rec.Kind)
	switch {
	case !slices.Contains(sealing.SubmissionKinds, kind) || !slices.Contains(sealing.Channels, rec.Channel):
		return sealing.Submission{}, "the sealed record names a kind or channel the service does not know"
	case rec.Corrects != nil:
		return sealing.Submission{}, "the record corrects another, and a correction publishes no event the Audit Log could confirm it by"
	case kind == sealing.SubmissionRevisedOffer:
		return sealing.Submission{}, "the sealed record does not name the record it revises"
	case kind == sealing.SubmissionVendorPackage:
		return sealing.Submission{}, "the sealed record does not name the Package it is for"
	case (rec.Envelope == nil) != (rec.GroupID == nil):
		return sealing.Submission{}, "the sealed record names an envelope without its group, or the reverse"
	case kind == sealing.SubmissionMainOffer && rec.Proof == nil:
		return sealing.Submission{}, "the sealed record of a main offer names no proof of delivery"
	case rec.Proof != nil && (rec.Proof.Kind == nil || !sealing.ProofKindFits(rec.Channel, *rec.Proof.Kind)):
		return sealing.Submission{}, "the sealed record names no kind of proof that fits its channel"
	}
	version, verr := strconv.Atoi(meta[metaKeyVersion])
	sealedAt, terr := time.Parse(time.RFC3339Nano, meta[metaSealedAt])
	if verr != nil || terr != nil {
		return sealing.Submission{}, "the object's metadata holds no key version or seal time"
	}
	sealVersion, tsaProfile := sealFacts(meta)
	out := sealing.Submission{
		ID: rec.SubmissionID, TenantID: tenantID, TenderID: rec.TenderID, Kind: kind, Channel: rec.Channel, SentAt: rec.SentAt, IssuedBy: rec.IssuerID,
		Envelope: rec.Envelope, GroupID: rec.GroupID, IncludedArtifactIDs: []uuid.UUID{}, SealedObjectKey: c.key,
		SealedHash: meta[metaSealedHash], SealKeyVersion: version, SealVersion: sealVersion, TSAProfile: tsaProfile, SealedAt: sealedAt,
		Source: sealing.SourceManual, SubmissionPackageID: rec.PackageID, SubmissionPackageHash: rec.PackageHash,
	}
	if rec.Source == sealing.SourceConnector {
		out.Source = sealing.SourceConnector
	}
	for _, a := range rec.Artifacts {
		out.IncludedArtifactIDs = append(out.IncludedArtifactIDs, a.ID)
	}
	if rec.Proof != nil {
		out.ProofDocumentVersionID, out.ProofKind = &rec.Proof.ID, rec.Proof.Kind
	}
	if rec.About != nil {
		out.AboutDocumentVersionID = &rec.About.ID
	}
	return out, ""
}
