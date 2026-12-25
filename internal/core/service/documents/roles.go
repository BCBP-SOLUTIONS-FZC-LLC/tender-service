package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultQuarantineRetry = "quarantine_retry"
	// ResultQuarantineRetry is the result type of a quarantine retry's idempotency row, which the approval reconciler's
	// sweep reads (§8.6).
	ResultQuarantineRetry = resultQuarantineRetry
	reasonHashMismatch    = "staging_hash_mismatch"
)

// Roles corrects a version's role and retries a quarantined version (§7.2.10, §7.2.11).
type Roles struct {
	hooks     portdoc.AuthoringHooks
	triggers  portlc.StageTriggers
	tx        port.Transactor
	tenders   portlc.TenderAccess
	store     portdoc.RoleStore
	profiles  port.ProfileSource
	ingestion portdoc.Ingestion
	evidence  port.EvidenceLog
	outbox    port.Outbox
	writes    *write.Runner
	lease     time.Duration
	metrics   port.Metrics
	now       func() time.Time
	newID     func() uuid.UUID
}

func NewRoles(tx port.Transactor, tenders portlc.TenderAccess, store portdoc.RoleStore, profiles port.ProfileSource,
	ingestion portdoc.Ingestion, log port.EvidenceLog, out port.Outbox, writes *write.Runner, lease time.Duration,
) *Roles {
	return &Roles{tx: tx, tenders: tenders, store: store, profiles: profiles, ingestion: ingestion, evidence: log, outbox: out,
		writes: writes, lease: lease, metrics: port.NopMetrics{}, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

func (r *Roles) WithMetrics(m port.Metrics) *Roles {
	r.metrics = m
	return r
}

func (r *Roles) Correct(ctx context.Context, id identity.Identity, tenderID, documentID, versionID uuid.UUID, role string, expected int) (documents.Version, error) {
	_, tender, err := r.version(ctx, id, tenderID, documentID, versionID)
	if err != nil {
		return documents.Version{}, err
	}
	prof, err := r.profiles.Latest(ctx, id.TenantID)
	if err != nil {
		return documents.Version{}, err
	}
	if !prof.HasRole(role) {
		return documents.Version{}, errcode.New(errcode.RoleNotInTaxonomy, "")
	}
	required, err := prepareRequired(ctx, r.hooks, id.TenantID, tender.Regime)
	if err != nil {
		return documents.Version{}, err
	}
	var out documents.Version
	err = r.tx.RunInTx(ctx, func(ctx context.Context) error {
		t, err := r.tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		out, err = r.store.SetRoleByPerson(ctx, id.TenantID, versionID, role, expected)
		if errors.Is(err, documents.ErrNotFound) {
			return r.correctionRefusal(ctx, id.TenantID, versionID)
		}
		if err != nil {
			return err
		}
		if err := r.append(ctx, id, tenderID, documents.EntryRoleChanged, map[string]any{
			"document_version_id": out.ID, "document_id": out.DocumentID, "document_role": out.Role,
			"role_source": string(out.RoleSource), "role_version": out.RoleVersion,
		}); err != nil {
			return err
		}
		if err := r.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentRoleCorrected, TenantID: id.TenantID, OrderingKey: t.ID, Subject: t.ID.String(),
			Payload: map[string]any{
				"tender_id": t.ID, "document_id": out.DocumentID, "document_version_id": out.ID, "document_role": out.Role,
				"role_version": out.RoleVersion, "corrected_by": id.UserID,
			},
		}); err != nil {
			return err
		}
		if r.hooks != nil {
			return r.hooks.CheckRequiredDocuments(ctx, id, tenderID, required)
		}
		return nil
	})
	if err == nil && r.triggers != nil {
		r.triggers.DocumentRole(ctx, id.TenantID, tenderID, out.ID, out.Role)
	}
	return out, err
}

// correctionRefusal names why a role correction matched no row: the version was deleted, or its role number moved.
func (r *Roles) correctionRefusal(ctx context.Context, tenantID, versionID uuid.UUID) error {
	cur, err := r.store.Get(ctx, tenantID, versionID)
	if err != nil {
		return err
	}
	if cur.DeletedAt != nil {
		return errcode.New(errcode.DocumentAlreadyDeleted, "")
	}
	return errcode.New(errcode.RoleVersionConflict, "")
}

// WithAuthoring names the Authoring module's required-document check, run on a role change (§7.2.20).
func (r *Roles) WithAuthoring(h portdoc.AuthoringHooks) *Roles {
	r.hooks = h
	return r
}

// WithStageTriggers names the stage trigger check, run after a role correction commits (§7.1.34).
func (r *Roles) WithStageTriggers(t portlc.StageTriggers) *Roles {
	r.triggers = t
	return r
}

// Retry returns a quarantined version to Received after asking ingestion to
// re-index it; an archive returns without a call (§7.2.11).
func (r *Roles) Retry(ctx context.Context, id identity.Identity, key *write.Key, tenderID, documentID, versionID uuid.UUID) (documents.Version, error) {
	v, _, err := r.version(ctx, id, tenderID, documentID, versionID)
	if err != nil {
		return v, err
	}
	if _, done, err := r.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return documents.Version{}, err
		}
		return r.store.Get(ctx, id.TenantID, versionID)
	}
	if v.DeletedAt != nil {
		return v, errcode.New(errcode.DocumentAlreadyDeleted, "")
	}
	switch {
	case v.IngestState != documents.IngestQuarantined:
		return v, errcode.New(errcode.VersionNotQuarantined, "")
	case v.ScanState == documents.ScanFailed && v.QuarantineReason != nil && *v.QuarantineReason == documents.ReasonEngineError:
		return r.retryScan(ctx, id, key, tenderID, versionID)
	case v.ScanState.Blocked(), v.QuarantineReason != nil && *v.QuarantineReason == reasonHashMismatch:
		return v, errcode.New(errcode.QuarantineNotRetryable, "")
	}
	archive := v.ArchiveExpansion != nil
	_, _, err = r.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   r.lease,
		Pending: &write.Pending{Type: resultQuarantineRetry, ID: versionID},
		Call: func(ctx context.Context, _ bool) error {
			if archive {
				return nil
			}
			err := r.ingestion.Reindex(ctx, id.TenantID, versionID)
			r.metrics.IngestionRetry(retryOutcome(err))
			return err
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if _, err := r.tenders.Lock(ctx, id.TenantID, tenderID); err != nil {
				return idempotency.Result{}, err
			}
			result := idempotency.Result{Status: 200, Type: resultQuarantineRetry, ID: versionID}
			out, err := r.store.RetryQuarantined(ctx, id.TenantID, versionID, archive)
			switch {
			case errors.Is(err, documents.ErrNotFound):
				// The re-index ran and ingestion's own event moved the version first (§7.2.12 step 3).
				return result, nil
			case err != nil:
				return idempotency.Result{}, err
			}
			return result, r.append(ctx, id, tenderID, documents.EntryIngestMoved, map[string]any{
				"document_version_id": out.ID, "from_state": string(documents.IngestQuarantined), "to_state": string(out.IngestState),
			})
		},
	})
	if err != nil {
		return v, err
	}
	return r.store.Get(ctx, id.TenantID, versionID)
}

// retryScan gives the versions sharing an object the scan engine failed on a new scan: they go back to pending with no
// attempts counted. Ingestion never had them, so no re-index is asked for (§7.2.11 step 8, §7.2.22 step 10).
func (r *Roles) retryScan(ctx context.Context, id identity.Identity, key *write.Key, tenderID, versionID uuid.UUID) (documents.Version, error) {
	_, _, err := r.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		t, err := r.tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		out, err := r.store.RetryScan(ctx, id.TenantID, versionID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if len(out) == 0 {
			return idempotency.Result{}, errcode.New(errcode.QuarantineNotRetryable, "")
		}
		for _, v := range out {
			if err := r.append(ctx, id, tenderID, documents.EntryIngestMoved, map[string]any{
				"document_version_id": v.ID, "from_state": string(documents.IngestQuarantined), "to_state": string(v.IngestState),
			}); err != nil {
				return idempotency.Result{}, err
			}
		}
		return idempotency.Result{Status: 200, Type: resultQuarantineRetry, ID: versionID}, r.takeShared(ctx, t, out[0].ObjectKey)
	})
	if err != nil {
		return documents.Version{}, err
	}
	return r.store.Get(ctx, id.TenantID, versionID)
}

// takeShared opens the retried versions whose object another version already had cleared, and announces those that are
// encrypted, as a new duplicate is (§7.2.22 step 12).
func (r *Roles) takeShared(ctx context.Context, t lifecycle.Tender, objectKey string) error {
	taken, err := r.store.TakeSharedScan(ctx, t.TenantID, objectKey)
	if err != nil {
		return err
	}
	for _, v := range taken {
		if v.AnnouncedAt == nil || v.DeletedAt != nil {
			continue
		}
		if err := r.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentVersionReceived, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(),
			Payload: documents.ReceivedEvent(v, t.Restricted),
		}); err != nil {
			return err
		}
	}
	return nil
}

// RepairStale deletes the row of a quarantine retry whose request stopped, so the Tender Admin's retry runs from the
// start. An ingestion event has moved the version out of quarantine when the re-index ran (§8.6, §7.2.12).
func (r *Roles) RepairStale(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	if err := r.writes.Release(ctx, row.TenantID, row.Key); err != nil {
		return port.StaleLeft, err
	}
	return port.StaleReleased, nil
}

// version reads a live, unpurged version of the Document for a Tender Admin with edit standing.
func (r *Roles) version(ctx context.Context, id identity.Identity, tenderID, documentID, versionID uuid.UUID) (documents.Version, lifecycle.Tender, error) {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return documents.Version{}, lifecycle.Tender{}, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := r.tenders.Load(ctx, id, tenderID, access.LevelEdit, false)
	if err != nil {
		return documents.Version{}, t, err
	}
	v, err := r.store.Get(ctx, id.TenantID, versionID)
	if errors.Is(err, documents.ErrNotFound) || (err == nil && (v.TenderID == nil || *v.TenderID != tenderID || v.DocumentID != documentID)) {
		return v, t, errcode.New(errcode.DocumentVersionNotFound, "")
	}
	if err == nil && v.PurgedAt != nil {
		return v, t, errcode.New(errcode.DocumentPurged, "")
	}
	return v, t, err
}

func (r *Roles) append(ctx context.Context, id identity.Identity, tenderID uuid.UUID, entryType string, facts map[string]any) error {
	_, err := r.evidence.Append(ctx, evidence.Draft{
		ID: r.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: r.now(), EntryType: entryType,
		Actor: person(id), Payload: facts, TraceID: id.RequestID,
	})
	return err
}

// retryOutcome names the result of a re-index request (§13.4 ingestion_retries_total).
func retryOutcome(err error) string {
	if err == nil {
		return "success"
	}
	if e, coded := errcode.As(err); coded && e.Code != errcode.IngestionUnavailable {
		return "failure"
	}
	return "error"
}
