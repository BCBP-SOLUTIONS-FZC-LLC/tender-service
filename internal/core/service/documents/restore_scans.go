package documents

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	restoreScanJob = "restore_reconciliation"
	restorePage    = 100
	// restoreListed bounds the objects one report names.
	restoreListed = 50

	reasonUnproven    = "object_unproven"
	reasonBlockedCopy = "blocked_file_under_object_lock"
)

// RestoreScans brings the scan states of a restored tenant back to what its objects prove (LLD §20.6). It runs only
// under RESTORE_HOLD, so no job claims the files meanwhile.
type RestoreScans struct {
	verdicts  *ScanVerdicts
	documents portdoc.ScanRestoreStore
	files     portdoc.ScanRestoreStore
	copies    portdoc.SealedCopies
	objects   port.ObjectStore
}

var _ portlc.ScanRecoverer = (*RestoreScans)(nil)

// NewRestoreScans takes verdicts wired with the files of §7.3.7.
func NewRestoreScans(verdicts *ScanVerdicts, documents, files portdoc.ScanRestoreStore, copies portdoc.SealedCopies,
	objects port.ObjectStore,
) *RestoreScans {
	own := *verdicts
	own.job = restoreScanJob // a repair is recorded under the restore's actor (§20.6)
	return &RestoreScans{verdicts: &own, documents: documents, files: files, copies: copies, objects: objects}
}

// RecoverScans handles each pending stored file once, under the row that names its object, and then lists the sealed
// copies that carry a blocked file.
func (r *RestoreScans) RecoverScans(ctx context.Context, tenantID uuid.UUID) (portlc.ScanRecovery, error) {
	var out portlc.ScanRecovery
	for _, store := range []portdoc.ScanRestoreStore{r.documents, r.files} {
		var after uuid.UUID
		seen := map[string]bool{}
		for {
			var page []documents.Version
			err := r.verdicts.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
				var err error
				page, err = store.PendingScans(ctx, tenantID, after, restorePage)
				return err
			})
			if err != nil {
				return out, err
			}
			for _, v := range page {
				after = v.ID
				if seen[v.ObjectKey] {
					continue
				}
				seen[v.ObjectKey] = true
				if err := r.recover(ctx, store, v, &out); err != nil {
					return out, err
				}
			}
			if len(page) < restorePage {
				break
			}
		}
	}
	var copies []string
	err := r.verdicts.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		copies, err = r.copies.BlockedSealedCopies(ctx, tenantID)
		return err
	})
	out.Blocked = len(copies)
	for _, key := range copies[:min(len(copies), restoreListed)] {
		out.BlockedList = append(out.BlockedList, portlc.UnrecreatedObject{Key: key, Reason: reasonBlockedCopy})
	}
	return out, err
}

// recover applies the row Scan states of §20.6 to one pending stored file.
func (r *RestoreScans) recover(ctx context.Context, store portdoc.ScanRestoreStore, v documents.Version, out *portlc.ScanRecovery) error {
	reask := func() error {
		return r.verdicts.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
			return store.ReaskScan(ctx, v.TenantID, v.ObjectKey)
		})
	}
	_, err := r.objects.Head(ctx, stagedKey(v.TenantID, v))
	if err == nil {
		out.Asked++
		return reask()
	}
	if !errors.Is(err, port.ErrObjectMissing) {
		return err
	}
	info, err := r.objects.Head(ctx, v.ObjectKey)
	if errors.Is(err, port.ErrObjectMissing) {
		// The open request and the cleared verdict go first, as the quarantine applies only to a file with neither.
		if err := reask(); err != nil {
			return err
		}
		if err := r.verdicts.BlockMissing(ctx, v); err != nil {
			return err
		}
		out.Missing++
		list(out, v.ObjectKey, documents.ReasonObjectMissing)
		return nil
	}
	if err != nil {
		return err
	}
	proof, ok := envelope.ProofOf(info.Metadata, v.ContentHash)
	ok = ok && info.VersionID != "" && info.Size == envelope.SealedSize(v.SizeBytes)
	// A document's key is bound to the row that names the object. A Deliverable file's is bound to the version the job
	// claimed, which restoreFile looks for among those sharing the object.
	if !v.File {
		ok = ok && proof.BoundVersion == v.KeyRowID()
	}
	restored := false
	if ok {
		o := portdoc.StoredObject{VersionID: info.VersionID, WrappedKey: proof.WrappedKey, KeyVersion: proof.KeyVersion, BoundVersion: proof.BoundVersion}
		if v.File {
			restored, ok, err = r.restoreFile(ctx, store, v, o)
		} else {
			restored, err = r.restoreDocument(ctx, store, v, o)
		}
		if err != nil {
			return err
		}
	}
	switch {
	case !ok:
		out.Unproven++
		list(out, v.ObjectKey, reasonUnproven)
	case restored:
		out.Restored++
	}
	return nil
}

func list(out *portlc.ScanRecovery, key, reason string) {
	if len(out.Listed) < restoreListed {
		out.Listed = append(out.Listed, portlc.UnrecreatedObject{Key: key, Reason: reason})
	}
}

// restoreDocument records the stored object and announces the versions, as the encryption job does (§7.2.19 steps 5
// and 6).
func (r *RestoreScans) restoreDocument(ctx context.Context, store portdoc.ScanRestoreStore, v documents.Version,
	o portdoc.StoredObject,
) (bool, error) {
	restored := false
	err := r.verdicts.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		var t lifecycle.Tender
		if v.TenderID != nil {
			var err error
			if t, err = r.verdicts.tenders.Lock(ctx, v.TenantID, *v.TenderID); err != nil {
				return err
			}
		}
		rows, err := store.RestoreEncrypted(ctx, v.TenantID, v.ObjectKey, o)
		if err != nil {
			return err
		}
		restored = len(rows) > 0
		events, _ := receivedEvents(t, rows)
		if len(events) == 0 {
			return nil
		}
		return r.verdicts.outbox.Enqueue(ctx, events...)
	})
	return restored, err
}

// restoreFile records the stored object and moves the Section in the same transaction (§7.3.7 step 12). It answers
// false for proven when the object's key is bound to none of the versions sharing it.
func (r *RestoreScans) restoreFile(ctx context.Context, store portdoc.ScanRestoreStore, v documents.Version,
	o portdoc.StoredObject,
) (restored, proven bool, err error) {
	notice := r.verdicts.prepareSharers(ctx, v.TenantID, v.ID)
	proven = true
	err = r.verdicts.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		_, sharers, err := r.verdicts.lockFile(ctx, v.TenantID, v.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(sharers, func(s documents.Version) bool { return s.ID == o.BoundVersion }) {
			proven = false
			return nil
		}
		rows, err := store.RestoreEncrypted(ctx, v.TenantID, v.ObjectKey, o)
		if err != nil || len(rows) == 0 {
			return err
		}
		restored = true
		ids := make([]uuid.UUID, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		return r.verdicts.fileHooks.FilesCleared(ctx, v.TenantID, *v.TenderID, ids, notice)
	})
	if errors.Is(err, documents.ErrNotFound) {
		return false, true, nil
	}
	return restored, proven, err
}
