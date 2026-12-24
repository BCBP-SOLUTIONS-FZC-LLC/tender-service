package documents

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

const sweepJob = "document_byte_sweep"

// ByteSweep removes the bytes that must not stay: every staged copy of a blocked or encrypted file, and the stored
// object of a blocked one (LLD §7.2.22 step 16).
type ByteSweep struct {
	batch   int
	tx      port.Transactor
	store   portdoc.SweepStore
	objects port.ObjectStore
	log     port.Logger
}

func NewByteSweep(batch int, tx port.Transactor, store portdoc.SweepStore, objects port.ObjectStore, log port.Logger) *ByteSweep {
	return &ByteSweep{batch: batch, tx: tx, store: store, objects: objects, log: log}
}

func (s *ByteSweep) RunOnce(ctx context.Context) (int, error) {
	refs, err := s.store.ClaimSwept(ctx, s.batch)
	if err != nil {
		return 0, err
	}
	port.FullBatch(ctx, len(refs), s.batch)
	for _, ref := range refs {
		result := ""
		if err := s.sweep(ctx, ref); err != nil {
			result = port.ItemRetry
			s.log.Error("the sweep of a file's bytes failed", map[string]any{
				"workload": sweepJob, "tenant_id": ref.TenantID.String(), "version_id": ref.VersionID.String(), "error": err.Error(),
			})
		}
		port.ItemResult(ctx, result)
		port.Tick(ctx)
	}
	return len(refs), nil
}

// judged is false for a file blocked with object_missing: nothing gave a verdict on its bytes, and after a restore the
// object at its key can be the only copy, so it stays until the Tender's purge (§7.2.22 step 16, §20.6).
func judged(reason *string) bool {
	return reason == nil || *reason != documents.ReasonObjectMissing
}

func (s *ByteSweep) sweep(ctx context.Context, ref portdoc.SweptRef) error {
	var keys []string
	var state documents.ScanState
	var upload *string // an encryption upload a block left under way
	var objectKey string
	err := s.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		if ref.Kind == documents.TargetContentVersion {
			f, err := s.store.SweptContent(ctx, ref.TenantID, ref.VersionID)
			if err != nil {
				return err
			}
			// The staged copy is named by the upload, the last part of the object key.
			state = f.State
			keys = []string{documents.StagingKey(ref.TenantID, documents.Version{ObjectKey: f.ObjectKey}.KeyRowID())}
			if f.State.Blocked() {
				objectKey, upload = f.ObjectKey, f.UploadID
				if judged(f.Reason) {
					keys = append(keys, f.ObjectKey)
				}
			}
			return nil
		}
		v, err := s.store.Get(ctx, ref.TenantID, ref.VersionID)
		if err != nil {
			return err
		}
		state = v.ScanState
		keys = []string{documents.StagingKey(v.TenantID, v.KeyRowID())}
		if state.Blocked() {
			objectKey, upload = v.ObjectKey, v.UploadID
			if judged(v.QuarantineReason) {
				keys = append(keys, v.ObjectKey)
			}
		}
		return nil
	})
	if errors.Is(err, documents.ErrNotFound) || (err == nil && len(keys) == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	// Aborted first: an aborted upload can no longer complete, so no encrypted copy appears after the deletes.
	if upload != nil {
		if err := s.objects.AbortUpload(ctx, objectKey, *upload); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if err := s.objects.DeleteStaged(ctx, k); err != nil {
			return err
		}
	}
	return s.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		return s.store.MarkBytesRemoved(ctx, ref.TenantID, ref.Kind, ref.VersionID, state)
	})
}
