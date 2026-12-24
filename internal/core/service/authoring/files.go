package authoring

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultFileUpload = "file_upload"
	tableUpload      = "idempotency_key"
	// uploadTTL is how long a file version's presigned PUT lives (§7.3.7 step 4).
	uploadTTL = 15 * time.Minute
)

type FileUpload struct {
	SectionID *uuid.UUID
	FileName  string
	MediaType string
	SizeBytes int64
	SHA256    string
}

// uploadRecord is what the upload-URL route keeps for the confirm (§7.3.7 step 4).
type uploadRecord struct {
	DeliverableID uuid.UUID `json:"deliverable_id"`
	SectionID     uuid.UUID `json:"section_id"`
	FileName      string    `json:"file_name"`
	MediaType     string    `json:"media_type"`
	SizeBytes     int64     `json:"size_bytes"`
	SHA256        string    `json:"sha256"`
	ObjectKey     string    `json:"object_key"`
}

type UploadURL struct {
	ID        uuid.UUID
	Put       port.PresignedPut
	ExpiresAt time.Time
	MaxBytes  int64
}

// fileTender loads the Tender and checks standing and the grant at edit level (§7.3.7 step 1).
func (a *Authoring) fileTender(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (lifecycle.Tender, error) {
	t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return lifecycle.Tender{}, err
	}
	return t, open(t)
}

// fileSection resolves the Section a file is recorded on and checks the file rule (§7.3.7 step 1).
func (a *Authoring) fileSection(ctx context.Context, id identity.Identity, t lifecycle.Tender, deliverableID uuid.UUID, sectionID *uuid.UUID) (target, error) {
	d, err := a.d.Reads.Deliverable(ctx, id.TenantID, t.ID, deliverableID)
	if errors.Is(err, authoring.ErrNotFound) {
		return target{}, errcode.New(errcode.DeliverableNotFound, "")
	}
	if err != nil {
		return target{}, err
	}
	sections, err := allSections(ctx, a.d.Reads, id.TenantID, d.ID)
	if err != nil {
		return target{}, err
	}
	var s *authoring.Section
	for i := range sections {
		if (sectionID == nil && d.NativeFile) || (sectionID != nil && sections[i].ID == *sectionID) {
			s = &sections[i]
			break
		}
	}
	if s == nil || (!d.NativeFile && len(s.Tiers) > 0) {
		return target{}, errcode.New(errcode.FileUploadNotAllowed, "")
	}
	return target{tender: t, section: *s, deliverable: d}, nil
}

// fileHolder checks the role and the states of the target (§7.3.7 steps 2 and 3) and returns the open steps it read.
func (a *Authoring) fileHolder(ctx context.Context, id identity.Identity, tg target) ([]portlc.Step, error) {
	d, s := tg.deliverable, tg.section
	var steps []portlc.Step
	if len(s.Tiers) == 0 {
		if id.LevelIn(d.OwningDepartmentID) == identity.LevelNone {
			return nil, errcode.New(errcode.RoleInsufficient, "")
		}
	} else {
		if id.LevelIn(d.OwningDepartmentID) < identity.LevelPreparator {
			return nil, errcode.New(errcode.RoleInsufficient, "")
		}
		var err error
		if steps, err = a.steps(ctx, id, d); err != nil {
			return nil, err
		}
		if !holds(steps, d, id.UserID) {
			return nil, errcode.New(errcode.NotStepHolder, "")
		}
	}
	if d.State != authoring.DeliverableNotStarted && d.State != authoring.DeliverableInPreparation {
		return nil, errcode.New(errcode.DeliverableStateConflict, "")
	}
	if s.State == authoring.SectionAbandoned {
		return nil, errcode.New(errcode.SectionStateConflict, "")
	}
	return steps, nil
}

// FileUploadURL stores the upload record on the idempotency row of its key and returns a presigned PUT (§7.3.7 steps 1 to 4).
func (a *Authoring) FileUploadURL(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, in FileUpload) (UploadURL, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return UploadURL{}, err
		}
		// The answer is a new upload permission, so view access is not enough (§10.3 rule 8).
		t, err := a.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, false)
		if err != nil {
			return UploadURL{}, err
		}
		rec, err := a.upload(ctx, id.TenantID, res.ID)
		if e, ok := errcode.As(err); ok && e.Code == errcode.UploadNotFound {
			rec, err = a.rewriteUpload(ctx, id, key, t, deliverableID, res.ID, in)
		}
		if err != nil {
			return UploadURL{}, err
		}
		return a.presignUpload(ctx, id.TenantID, res.ID, rec)
	}
	t, err := a.fileTender(ctx, id, tenderID)
	if err != nil {
		return UploadURL{}, err
	}
	tg, err := a.fileSection(ctx, id, t, deliverableID, in.SectionID)
	if err != nil {
		return UploadURL{}, err
	}
	if in.SizeBytes > a.d.FileMaxBytes {
		return UploadURL{}, errcode.New(errcode.UploadTooLarge, "").With("max_bytes", a.d.FileMaxBytes)
	}
	if _, err := a.fileHolder(ctx, id, tg); err != nil {
		return UploadURL{}, err
	}
	res, _, err := a.d.Writes.Local(ctx, id.TenantID, key, func(context.Context) (idempotency.Result, error) {
		return idempotency.Result{Status: 201, Type: resultFileUpload, ID: a.newID()}, nil
	})
	if err != nil {
		return UploadURL{}, err
	}
	rec, err := a.storeUpload(ctx, id, key, deliverableID, tg.section.ID, res.ID, in)
	if err != nil {
		return UploadURL{}, err
	}
	return a.presignUpload(ctx, id.TenantID, res.ID, rec)
}

// storeUpload writes the upload record on the key row. The key's completion clears the row's protected column, so
// the record is written after the completion, and again on a replay that finds it missing.
func (a *Authoring) storeUpload(ctx context.Context, id identity.Identity, key *write.Key, deliverableID, sectionID, uploadID uuid.UUID, in FileUpload) (uploadRecord, error) {
	rec := uploadRecord{
		DeliverableID: deliverableID, SectionID: sectionID, FileName: in.FileName, MediaType: in.MediaType, SizeBytes: in.SizeBytes,
		SHA256: in.SHA256, ObjectKey: authoring.FileObjectKey(id.TenantID, sectionID, uploadID),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return uploadRecord{}, err
	}
	protected, err := a.d.Crypto.Encrypt(ctx, id.TenantID, tableUpload, uploadID, raw)
	if err != nil {
		return uploadRecord{}, err
	}
	return rec, a.d.Store.SetUploadRecord(ctx, id.TenantID, key.Value, protected)
}

// rewriteUpload rebuilds the record of a completed key whose first request stopped before storing it. The
// fingerprint covers the body, so the replayed request names the same Section and file.
func (a *Authoring) rewriteUpload(ctx context.Context, id identity.Identity, key *write.Key, t lifecycle.Tender, deliverableID, uploadID uuid.UUID, in FileUpload) (uploadRecord, error) {
	tg, err := a.fileSection(ctx, id, t, deliverableID, in.SectionID)
	if err != nil {
		return uploadRecord{}, err
	}
	return a.storeUpload(ctx, id, key, deliverableID, tg.section.ID, uploadID, in)
}

// presignUpload lets the file be written to staging, where its plain bytes wait for the scan (§7.3.7 step 4).
func (a *Authoring) presignUpload(ctx context.Context, tenantID, uploadID uuid.UUID, rec uploadRecord) (UploadURL, error) {
	put, err := a.d.Objects.PresignPut(ctx, authoring.UploadStagingKey(tenantID, rec.ObjectKey), base64SHA256(rec.SHA256), rec.SizeBytes, uploadTTL)
	if err != nil {
		return UploadURL{}, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return UploadURL{ID: uploadID, Put: put, ExpiresAt: a.now().Add(uploadTTL), MaxBytes: a.d.FileMaxBytes}, nil
}

func (a *Authoring) upload(ctx context.Context, tenantID, uploadID uuid.UUID) (uploadRecord, error) {
	protected, err := a.d.Store.UploadRecord(ctx, tenantID, uploadID)
	if errors.Is(err, authoring.ErrNotFound) {
		return uploadRecord{}, errcode.New(errcode.UploadNotFound, "")
	}
	if err != nil {
		return uploadRecord{}, err
	}
	raw, err := a.decrypt(ctx, tenantID, tableUpload, uploadID, protected)
	if err != nil {
		return uploadRecord{}, err
	}
	var rec uploadRecord
	return rec, json.Unmarshal([]byte(raw), &rec)
}

type FileConfirm struct {
	UploadID             uuid.UUID
	SectionID            *uuid.UUID
	SHA256               string
	CausedByCommentID    *uuid.UUID
	SectionRecordVersion int64
}

// ConfirmFile records the uploaded file as the Section's new version once its stored size and checksum match
// (§7.3.7 steps 5 to 10).
func (a *Authoring) ConfirmFile(ctx context.Context, id identity.Identity, key *write.Key, tenderID, deliverableID uuid.UUID, in FileConfirm) (Submitted, bool, error) {
	if res, done, err := a.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err == nil {
			err = a.replayVisible(ctx, id, tenderID)
		}
		if err != nil {
			return Submitted{}, false, err
		}
		return a.confirmReplay(ctx, id, tenderID, res.ID)
	}
	t, err := a.fileTender(ctx, id, tenderID)
	if err != nil {
		return Submitted{}, false, err
	}
	rec, err := a.upload(ctx, id.TenantID, in.UploadID)
	if err != nil {
		return Submitted{}, false, err
	}
	if rec.DeliverableID != deliverableID || (in.SectionID != nil && *in.SectionID != rec.SectionID) {
		return Submitted{}, false, errcode.New(errcode.UploadNotFound, "")
	}
	tg, err := a.fileSection(ctx, id, t, deliverableID, &rec.SectionID)
	if err != nil {
		return Submitted{}, false, err
	}
	steps, err := a.fileHolder(ctx, id, tg)
	if err != nil {
		return Submitted{}, false, err
	}
	if err := a.checkUpload(ctx, id.TenantID, rec, in.SHA256); err != nil {
		return Submitted{}, false, err
	}
	kti, err := a.d.Reads.LatestKTI(ctx, id.TenantID, tenderID)
	if err != nil {
		return Submitted{}, false, err
	}
	p := prepared{
		version: authoring.ContentVersion{
			ID: a.newID(), TenantID: id.TenantID, SectionID: rec.SectionID, ObjectKey: rec.ObjectKey, ContentHash: rec.SHA256,
			AuthorID: id.UserID, KTIVersionID: kti, CausedByCommentID: in.CausedByCommentID, FileName: &rec.FileName, MediaType: &rec.MediaType,
			SizeBytes: &rec.SizeBytes,
		},
		recipients: a.recipients(ctx, id, tg.tender, tg.deliverable, steps),
	}
	var out Submitted
	res, replayed, err := a.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		out, err = a.record(ctx, id, tenderID, deliverableID, in.SectionRecordVersion, p, nil)
		return idempotency.Result{Status: 201, Type: resultContentVersion, ID: p.version.ID}, err
	})
	if err != nil || !replayed {
		return out, replayed, err
	}
	return a.submitted(ctx, id, tenderID, rec.SectionID, res.ID)
}

// checkUpload compares the confirmed hash with what an earlier confirmation of the upload recorded, or with the staged
// object. A recorded upload may have no staged object any more (§7.3.7 step 5).
func (a *Authoring) checkUpload(ctx context.Context, tenantID uuid.UUID, rec uploadRecord, confirmed string) error {
	var prior authoring.ContentVersion
	err := a.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		prior, err = a.d.Store.LockUploadVersion(ctx, tenantID, rec.SectionID, rec.ObjectKey)
		return err
	})
	switch {
	case err == nil:
		if err := prior.FileRefusal(); err != nil && prior.ScanState != authoring.ScanPending {
			return err
		}
		if confirmed != rec.SHA256 || prior.ContentHash != rec.SHA256 {
			return errcode.New(errcode.UploadHashMismatch, "")
		}
		return nil
	case !errors.Is(err, authoring.ErrNotFound):
		return err
	}
	info, err := a.d.Objects.Head(ctx, authoring.UploadStagingKey(tenantID, rec.ObjectKey))
	switch {
	case errors.Is(err, port.ErrObjectMissing):
		return errcode.New(errcode.UploadNotFound, "")
	case err != nil:
		return errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	case info.SHA256 != base64SHA256(confirmed) || confirmed != rec.SHA256 || info.Size != rec.SizeBytes:
		return errcode.New(errcode.UploadHashMismatch, "")
	}
	return nil
}

// inheritUpload gives a later version of one upload the earlier one's scan state and key, read with that row locked: the
// versions share one stored object, so it is scanned and encrypted once (§7.3.7 step 6).
func (a *Authoring) inheritUpload(ctx context.Context, v authoring.ContentVersion) (authoring.ContentVersion, error) {
	prior, err := a.d.Store.LockUploadVersion(ctx, v.TenantID, v.SectionID, v.ObjectKey)
	if errors.Is(err, authoring.ErrNotFound) {
		v.ScanState = authoring.ScanPending
		return v, nil
	}
	if err != nil {
		return v, err
	}
	if prior.ScanState != authoring.ScanPending {
		if err := prior.FileRefusal(); err != nil {
			return v, err
		}
	}
	v.ScanState, v.ScanEngine, v.ScanClearedAt, v.ScanCompletedAt = prior.ScanState, prior.ScanEngine, prior.ScanClearedAt, prior.ScanCompletedAt
	v.ObjectVersionID, v.WrappedDataKey, v.DataKeyVersion = prior.ObjectVersionID, prior.WrappedDataKey, prior.DataKeyVersion
	v.EncryptedAt, v.BoundVersionID = prior.EncryptedAt, prior.BoundVersionID
	return v, nil
}

// confirmReplay answers a completed confirmation from its content version alone, because the upload record dies with the
// upload-URL key row, earlier than the confirmation's own key row (§10.3 rule 8).
func (a *Authoring) confirmReplay(ctx context.Context, id identity.Identity, tenderID, versionID uuid.UUID) (Submitted, bool, error) {
	versions, err := a.d.Reads.ContentVersionsByID(ctx, id.TenantID, []uuid.UUID{versionID})
	if err != nil {
		return Submitted{}, true, err
	}
	v, ok := versions[versionID]
	if !ok {
		return Submitted{}, true, errcode.New(errcode.ContentVersionNotFound, "")
	}
	return a.submitted(ctx, id, tenderID, v.SectionID, versionID)
}

// base64SHA256 turns a hex SHA-256 into the base64 form object storage reports.
func base64SHA256(hexSum string) string {
	b, err := hex.DecodeString(hexSum)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}
