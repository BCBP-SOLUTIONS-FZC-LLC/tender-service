package documents

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// WithTenantDocuments names the store of the tenant-level versions and the resolver of the Procurement department,
// which admits a Procurement user to the upload routes (§7.2.21 step 1).
func (s *Documents) WithTenantDocuments(store portdoc.TenantStore, depts port.SystemDepartments) *Documents {
	s.tenant, s.sysDepts = store, depts
	return s
}

// tenantWriter admits a department approver, a Procurement user or a Tenant Admin (§7.2.21 step 1).
func (s *Documents) tenantWriter(ctx context.Context, id identity.Identity) error {
	if id.IsTenantAdmin() {
		return nil
	}
	for _, level := range id.Departments {
		if level == identity.LevelApprover {
			return nil
		}
	}
	if s.sysDepts != nil {
		sys, err := s.sysDepts.Resolve(ctx, id.TenantID)
		if err != nil {
			return err
		}
		if sys.IsProcurement(id) {
			return nil
		}
	}
	return errcode.New(errcode.RoleInsufficient, "")
}

// TenantUploadURLs mints one staging slot per file for tenant-level versions. It writes no row (§7.2.21 steps 1 and 2).
func (s *Documents) TenantUploadURLs(ctx context.Context, id identity.Identity, files []documents.Upload) ([]documents.Slot, error) {
	if err := s.tenantWriter(ctx, id); err != nil {
		return nil, err
	}
	return s.mintSlots(ctx, id, files, false, func(hash string) (documents.Version, error) {
		return s.tenant.LiveTenantOriginal(ctx, id.TenantID, hash)
	})
}

// TenantRecord confirms uploaded files as tenant-level versions. It locks no Tender; the evidence goes to the tenant
// chain (§7.2.21 steps 3 and 4).
func (s *Documents) TenantRecord(ctx context.Context, id identity.Identity, key *write.Key, items []documents.Recording) ([]documents.Version, bool, error) {
	if _, done, err := s.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return nil, false, err
		}
		// A tenant-level version has no Tender and no user read, so the writer check is the access to it.
		if err := s.tenantWriter(ctx, id); err != nil {
			return nil, false, err
		}
		recorded, err := s.stored(ctx, id.TenantID, items)
		return recorded, true, err
	}
	if err := s.tenantWriter(ctx, id); err != nil {
		return nil, false, err
	}
	if len(items) > documents.MaxBatch {
		return nil, false, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	drafts := make([]documents.Version, len(items))
	for i, it := range items {
		if err := s.checkSize(it.Upload.SizeBytes, false); err != nil {
			return nil, false, err
		}
		if err := s.checkStaged(ctx, id.TenantID, it); err != nil {
			return nil, false, err
		}
		name, purpose := it.Upload.Name, it.Purpose
		drafts[i] = documents.Version{
			ID: it.UploadID, TenantID: id.TenantID, TenantLevel: true, TenantPurpose: &purpose,
			ObjectKey: documents.TenantObjectKey(id.TenantID, it.UploadID), ContentHash: it.Upload.SHA256, SizeBytes: it.Upload.SizeBytes,
			MediaType: it.Upload.MediaType, Role: documents.RoleUnknown, RoleSource: documents.RoleClaim, Name: &name,
			DocumentID: s.newID(), VersionNo: 1,
		}
	}
	var recorded []documents.Version
	var dupObjects []string
	replayed, err := s.local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		recorded, dupObjects = nil, nil
		for _, v := range drafts {
			out, dup, err := s.insertTenant(ctx, person(id), id.RequestID, v)
			if err != nil {
				return idempotency.Result{}, err
			}
			recorded = append(recorded, out)
			if dup {
				dupObjects = append(dupObjects, documents.StagingKey(id.TenantID, v.ID))
			}
		}
		return idempotency.Result{Status: 201, Type: resultVersion, ID: drafts[0].ID}, nil
	})
	if err != nil {
		return nil, false, err
	}
	for _, k := range dupObjects {
		_ = s.objects.DeleteStaged(ctx, k)
	}
	if replayed {
		recorded, err = s.stored(ctx, id.TenantID, items)
		return recorded, true, err
	}
	return recorded, false, nil
}

// insertTenant writes one tenant-level version in the recording transaction (§7.2.21 step 3).
func (s *Documents) insertTenant(ctx context.Context, actor evidence.Actor, traceID string, v documents.Version) (documents.Version, bool, error) {
	v.ReceivedAt = s.now()
	orig, err := s.tenant.LiveTenantOriginal(ctx, v.TenantID, v.ContentHash)
	if err == nil && orig.ID == v.ID {
		// The upload id is already recorded: the insert below finds it and returns the version it made.
		err = documents.ErrNotFound
	}
	if err == nil {
		// A tenant file takes no Tender lock, so the original is read again under its row lock: an encryption that
		// finished is inherited, and one still running waits and then copies to this duplicate (§7.2.19 step 5).
		if orig, err = s.tenant.GetForUpdate(ctx, v.TenantID, orig.ID); err != nil {
			return v, false, err
		}
		// Deleted or purged while the lock was waited for: its object may already be gone (LLD §7.2.8).
		if orig.DeletedAt != nil || orig.PurgedAt != nil || orig.ScanState.Blocked() {
			err = documents.ErrNotFound
		}
	}
	dup := err == nil
	switch {
	case dup:
		inherit(&v, orig)
		if v.WrappedDataKey != nil && v.IsLibraryItem() {
			at := s.now()
			v.AnnouncedAt = &at
		}
	case !errors.Is(err, documents.ErrNotFound):
		return v, false, err
	}
	out, inserted, err := s.tenant.InsertTenant(ctx, v)
	if err != nil {
		return out, false, err
	}
	if !inserted {
		out, err = s.store.Get(ctx, v.TenantID, v.ID)
		if err == nil && (!out.TenantLevel || out.ContentHash != v.ContentHash) {
			return documents.Version{}, false, errcode.New(errcode.UploadNotFound, "")
		}
		return out, false, err
	}
	entry, facts := documents.EntryReceived, receivedFacts(out)
	if dup {
		entry = documents.EntryDuplicate
		facts["duplicate_of_id"] = orig.ID
	}
	if _, err := s.evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: v.TenantID, ChainKey: v.TenantID, OccurredAt: s.now(), EntryType: entry,
		Actor: actor, Payload: facts, TraceID: traceID,
	}); err != nil {
		return out, false, err
	}
	if dup && out.AnnouncedAt != nil {
		return out, dup, s.outbox.Enqueue(ctx, TenantReceivedEvent(out))
	}
	return out, dup, nil
}

// TenantReceivedEvent is TenderDocumentVersionReceived for a tenant-level version, ordered by the tenant (§7.2.19 step 6).
func TenantReceivedEvent(v documents.Version) port.Event {
	return port.Event{
		Type: documents.EventDocumentVersionReceived, TenantID: v.TenantID, OrderingKey: v.TenantID, Subject: v.TenantID.String(),
		Payload: documents.ReceivedEvent(v, false),
	}
}

// TenantVersion answers the Company Records Service whether a tenant-level version exists. A version of a Tender or a
// handover, an unknown version and a purged one answer alike (§7.2.21 step 8).
func (s *Documents) TenantVersion(ctx context.Context, tenantID, versionID uuid.UUID) (documents.TenantView, error) {
	v, err := s.tenant.TenantView(ctx, tenantID, versionID)
	if errors.Is(err, documents.ErrNotFound) {
		return v, errcode.New(errcode.DocumentNotFound, "")
	}
	return v, err
}
