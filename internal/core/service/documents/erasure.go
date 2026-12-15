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
// The object is removed before the transaction, because the object store is a peer; the transaction deletes the row with
// the reason erasure, purges it and appends the entries (§7.2.8 steps 3 to 5).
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
	if err := removeObject(ctx, e.objects, e.store.ObjectSharers, v); err != nil {
		return false, err
	}
	alreadyDeleted := v.DeletedAt != nil
	err = e.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		erased, err := e.store.EraseNow(ctx, tenantID, versionID)
		if errors.Is(err, documents.ErrNotFound) {
			return errcode.New(errcode.ErasureRefusedCited, "")
		}
		if err != nil {
			return err
		}
		chain := tenantID
		if erased.TenderID != nil {
			chain = *erased.TenderID
		}
		if !alreadyDeleted {
			if err := e.append(ctx, erased, chain, documents.EntryDeleted, documents.DeletedFacts(erased)); err != nil {
				return err
			}
		}
		purged, err := e.store.Purge(ctx, tenantID, versionID)
		if err != nil {
			return err
		}
		if err := e.append(ctx, purged, chain, documents.EntryPurged, documents.PurgedFacts(purged)); err != nil {
			return err
		}
		return e.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentPurged, TenantID: tenantID, OrderingKey: chain, Subject: chain.String(), Payload: documents.PurgedEvent(purged),
		})
	})
	return err == nil, err
}

func (e *Erasure) append(ctx context.Context, v documents.Version, chain uuid.UUID, entry string, facts map[string]any) error {
	_, err := e.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: v.TenantID, ChainKey: chain, OccurredAt: time.Now().UTC(), EntryType: entry,
		Actor: evidence.JobActor(erasureJob), Payload: facts,
	})
	return err
}
