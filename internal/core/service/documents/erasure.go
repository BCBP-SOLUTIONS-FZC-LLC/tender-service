package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

// Erasure purges one document version for an erasure request (§19.4 step 6). It runs under the retention purge role.
type Erasure struct {
	tx       port.Transactor
	store    portdoc.ErasureStore
	objects  port.ObjectStore
	evidence port.EvidenceLog
	outbox   port.Outbox
}

func NewErasure(tx port.Transactor, store portdoc.ErasureStore, objects port.ObjectStore, log port.EvidenceLog, out port.Outbox) *Erasure {
	return &Erasure{tx: tx, store: store, objects: objects, evidence: log, outbox: out}
}

const erasureJob = "erasure"

// EraseVersion reports whether it purged the version now; a version that is gone or already purged answers false. A cited
// version answers ERASURE_REFUSED_CITED, which a record that cited it after the request makes possible (§19.4 step 6).
// The first transaction deletes the row with the reason erasure and appends the deleted entry; it refuses a cited version,
// so the bytes are never removed from a version that a record cites. The object is removed after it commits, because the
// object store is a peer, and a second transaction purges the row and appends the purged entry and the event (§7.2.8
// steps 3 to 5). A failure between the two leaves a deleted, unpurged version, which the next run takes up again.
func (e *Erasure) EraseVersion(ctx context.Context, tenantID, versionID uuid.UUID) (bool, error) {
	v, err := e.store.Get(ctx, tenantID, versionID)
	switch {
	case errors.Is(err, documents.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case v.PurgedAt != nil:
		return false, nil
	case v.Cited:
		return false, errcode.New(errcode.ErasureRefusedCited, "")
	}
	alreadyDeleted := v.DeletedAt != nil
	var chain uuid.UUID
	err = e.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		erased, err := e.store.EraseNow(ctx, tenantID, versionID)
		if errors.Is(err, documents.ErrNotFound) {
			return errcode.New(errcode.ErasureRefusedCited, "")
		}
		if err != nil {
			return err
		}
		chain = tenantID
		if erased.TenderID != nil {
			chain = *erased.TenderID
		}
		if alreadyDeleted {
			return nil
		}
		return e.append(ctx, erased, chain, documents.EntryDeleted, documents.DeletedFacts(erased))
	})
	if err != nil {
		return false, err
	}
	if err := removeObject(ctx, e.objects, e.store.ObjectSharers, v); err != nil {
		return false, err
	}
	err = e.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		purged, err := e.store.Purge(ctx, tenantID, versionID)
		if errors.Is(err, documents.ErrNotFound) {
			return errPurgeRefused
		}
		if err != nil {
			return err
		}
		if purged.Encrypted() && !v.Encrypted() {
			return errEncryptedMeanwhile
		}
		if err := e.append(ctx, purged, chain, documents.EntryPurged, documents.PurgedFacts(purged)); err != nil {
			return err
		}
		// A tenant-level version announces its purge only when it was handed to ingestion (§7.2.8 step 5).
		if purged.TenderID == nil && !purged.HandedToIngestion() {
			return nil
		}
		return e.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentPurged, TenantID: tenantID, OrderingKey: chain, Subject: chain.String(), Payload: documents.PurgedEvent(purged),
		})
	})
	// The row now names the encrypted object, so the version is taken up again to remove that one.
	if errors.Is(err, errEncryptedMeanwhile) {
		return e.EraseVersion(ctx, tenantID, versionID)
	}
	if errors.Is(err, errPurgeRefused) {
		return false, e.purgeRefused(ctx, tenantID, versionID)
	}
	return err == nil, err
}

// errPurgeRefused marks a purge that matched no row: the version was purged by another run, or a record cited it after
// the deletion.
var errPurgeRefused = errors.New("document erasure: the purge matched no row")

// purgeRefused answers a purge that matched no row: nothing when another run purged the version, else the refusal of a
// version a record cited after the deletion.
func (e *Erasure) purgeRefused(ctx context.Context, tenantID, versionID uuid.UUID) error {
	v, err := e.store.Get(ctx, tenantID, versionID)
	switch {
	case errors.Is(err, documents.ErrNotFound):
		return nil
	case err != nil:
		return err
	case v.PurgedAt != nil:
		return nil
	}
	return errcode.New(errcode.ErasureRefusedCited, "")
}

func (e *Erasure) append(ctx context.Context, v documents.Version, chain uuid.UUID, entry string, facts map[string]any) error {
	_, err := e.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: v.TenantID, ChainKey: chain, OccurredAt: time.Now().UTC(), EntryType: entry,
		Actor: evidence.JobActor(erasureJob), Payload: facts,
	})
	return err
}
