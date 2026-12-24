package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var (
	_ portlc.DepartureStore   = (*Store)(nil)
	_ portlc.DestructionStore = (*Store)(nil)
)

func departure(r sqlcgen.TenantDeparture) (lifecycle.Departure, error) {
	d := lifecycle.Departure{
		TenantID: r.DepartingTenantID, State: string(r.State), LastStateChangedAt: pg.FromTimestamp(r.LastStateChangedAt),
		WindowOpenedAt: pg.FromTimestamp(r.WindowOpenedAt), ExportID: pg.FromUUID(r.ExportID), ExportReadyAt: pg.FromTimestamp(r.ExportReadyAt),
		DestructionStep: int(r.DestructionStep), DestructionStarted: pg.FromTimestamp(r.DestructionStartedAt), DestroyedAt: pg.FromTimestamp(r.DestroyedAt),
		PurgedEventID: pg.FromUUID(r.PurgedEventID),
	}
	if s := pg.FromText(r.ExportTokenSha256); s != nil {
		d.ExportTokenSHA256 = *s
	}
	if s := pg.FromText(r.Protected); s != nil {
		d.Protected = *s
	}
	if s := pg.FromText(r.ExportLinkProtected); s != nil {
		d.ExportLinkProtected = *s
	}
	if s := pg.FromText(r.ExportManifestSha256); s != nil {
		d.ExportManifestHash = *s
	}
	if len(r.ExportParts) > 0 {
		if err := json.Unmarshal(r.ExportParts, &d.ExportParts); err != nil {
			return d, fmt.Errorf("departure export parts: %w", err)
		}
	}
	return d, nil
}

func departureResult(row sqlcgen.TenantDeparture, err error) (lifecycle.Departure, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.Departure{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.Departure{}, fmt.Errorf("tenant departure: %w", err)
	}
	return departure(row)
}

func (s *Store) Departure(ctx context.Context, tenantID uuid.UUID) (lifecycle.Departure, error) {
	var row sqlcgen.TenantDeparture
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenantDeparture(ctx, tenantID)
		return e
	})
	return departureResult(row, err)
}

func (s *Store) LockDeparture(ctx context.Context, tenantID uuid.UUID) (lifecycle.Departure, error) {
	var row sqlcgen.TenantDeparture
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.LockTenantDeparture(ctx, tenantID)
		return e
	})
	return departureResult(row, err)
}

func (s *Store) DepartureByExport(ctx context.Context, exportID uuid.UUID) (lifecycle.Departure, error) {
	var row sqlcgen.TenantDeparture
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenantDepartureByExport(ctx, pg.UUID(&exportID))
		return e
	})
	return departureResult(row, err)
}

func (s *Store) InsertDeparture(ctx context.Context, tenantID uuid.UUID, state string, t portlc.DepartureTimes) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.InsertTenantDeparture(ctx, sqlcgen.InsertTenantDepartureParams{
			TenantID: tenantID, State: sqlcgen.TenantDepartureState(state), ChangedAt: pg.Timestamp(t.ChangedAt),
			WindowOpenedAt: pg.Timestamp(t.WindowOpenedAt), DestructionStartedAt: pg.Timestamp(t.DestructionStartedAt),
			PurgedEventID: pg.UUID(t.PurgedEventID),
		})
	})
}

// changed turns the rows a guarded update touched into its answer.
func (s *Store) changed(ctx context.Context, fn func(q *sqlcgen.Queries) (int64, error)) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = fn(q)
		return e
	})
	return n > 0, err
}

func (s *Store) MoveDeparture(ctx context.Context, tenantID uuid.UUID, from, to string, t portlc.DepartureTimes) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.MoveTenantDeparture(ctx, sqlcgen.MoveTenantDepartureParams{
			ToState: sqlcgen.TenantDepartureState(to), FromState: sqlcgen.TenantDepartureState(from), TenantID: tenantID,
			ChangedAt: pg.Timestamp(t.ChangedAt), WindowOpenedAt: pg.Timestamp(t.WindowOpenedAt), DestructionStartedAt: pg.Timestamp(t.DestructionStartedAt),
			PurgedEventID: pg.UUID(t.PurgedEventID),
		})
	})
}

func (s *Store) NoteStateChange(ctx context.Context, tenantID uuid.UUID, changedAt time.Time) error {
	_, err := s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.NoteTenantStateChange(ctx, sqlcgen.NoteTenantStateChangeParams{TenantID: tenantID, ChangedAt: pg.Timestamp(&changedAt)})
	})
	return err
}

func (s *Store) SetContact(ctx context.Context, tenantID uuid.UUID, protected string) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.SetDepartureContact(ctx, sqlcgen.SetDepartureContactParams{TenantID: tenantID, Protected: pg.Text(&protected)})
	})
}

func (s *Store) StartExport(ctx context.Context, tenantID, exportID uuid.UUID) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.StartDepartureExport(ctx, sqlcgen.StartDepartureExportParams{TenantID: tenantID, ExportID: pg.UUID(&exportID)})
	})
}

func (s *Store) MarkExportReady(ctx context.Context, tenantID, exportID uuid.UUID, readyAt time.Time, parts []lifecycle.ExportPart, manifestSHA256 string) (bool, error) {
	raw, err := json.Marshal(parts)
	if err != nil {
		return false, err
	}
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.MarkDepartureExportReady(ctx, sqlcgen.MarkDepartureExportReadyParams{
			TenantID: tenantID, ExportID: pg.UUID(&exportID), ReadyAt: pg.Timestamp(&readyAt), Parts: raw, ManifestSha256: pg.Text(&manifestSHA256),
		})
	})
}

func (s *Store) SetExportToken(ctx context.Context, tenantID, exportID uuid.UUID, sha256, protected string) (bool, error) {
	var link *string
	if protected != "" {
		link = &protected
	}
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.SetDepartureExportToken(ctx, sqlcgen.SetDepartureExportTokenParams{
			TenantID: tenantID, ExportID: pg.UUID(&exportID), TokenSha256: pg.Text(&sha256), LinkProtected: pg.Text(link),
		})
	})
}

func (s *Store) NoteAttempt(ctx context.Context, tenantID uuid.UUID, at time.Time) error {
	_, err := s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.NoteDepartureAttempt(ctx, sqlcgen.NoteDepartureAttemptParams{TenantID: tenantID, AttemptedAt: pg.Timestamp(&at)})
	})
	return err
}

func (s *Store) ClearExport(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) { return q.ClearDepartureExport(ctx, tenantID) })
}

func (s *Store) WithWork(ctx context.Context, limit int) ([]lifecycle.Departure, error) {
	var rows []sqlcgen.TenantDeparture
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDeparturesWithWork(ctx, int32(limit)) //nolint:gosec // a configured batch size
		return e
	})
	out := make([]lifecycle.Departure, 0, len(rows))
	for _, r := range rows {
		d, derr := departure(r)
		if derr != nil {
			return nil, derr
		}
		out = append(out, d)
	}
	return out, err
}

func (s *Store) SetDestructionStep(ctx context.Context, tenantID uuid.UUID, step int) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.SetDestructionStep(ctx, sqlcgen.SetDestructionStepParams{TenantID: tenantID, Step: int16(step)}) //nolint:gosec // 1 to 7
	})
}

func (s *Store) MarkDestroyed(ctx context.Context, tenantID uuid.UUID, at time.Time) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.MarkDepartureDestroyed(ctx, sqlcgen.MarkDepartureDestroyedParams{TenantID: tenantID, DestroyedAt: pg.Timestamp(&at)})
	})
}

// EncryptionClosed reports whether the tenant's departure is destroying or destroyed, from which the encryption adapter
// makes no new encryption and no new data key for it (LLD §3.10). The table has no row-level security, so the read
// needs no tenant transaction.
func (s *Store) EncryptionClosed(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	var closed bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		closed, e = q.EncryptionClosed(ctx, tenantID)
		return e
	})
	if err != nil {
		return false, fmt.Errorf("encryption write gate: %w", err)
	}
	return closed, nil
}

func (s *Store) WorkAges(ctx context.Context) (map[string]time.Duration, error) {
	var rows []sqlcgen.OldestDepartureWorkRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.OldestDepartureWork(ctx)
		return e
	})
	out := make(map[string]time.Duration, len(rows))
	for _, r := range rows {
		out[r.Step] = time.Duration(r.AgeSeconds * float64(time.Second))
	}
	return out, err
}

func keyDestruction(r sqlcgen.KeyDestruction) lifecycle.KeyDestruction {
	return lifecycle.KeyDestruction{
		ID: r.ID, TenantID: r.DepartedTenantID, Purpose: r.KeyPurpose, KeyName: r.KeyName, Reason: r.Reason,
		AuthorizedBy: r.AuthorizedByEventID, ApprovedAt: r.ApprovedAt, RecordedAt: r.RecordedAt,
		DestroyedAt: pg.FromTimestamp(r.DestroyedAt), AuditEvent: r.AuditEventID, DestroyedEvent: pg.FromUUID(r.DestroyedEventID),
	}
}

func (s *Store) KeyDestruction(ctx context.Context, tenantID uuid.UUID, keyName string) (lifecycle.KeyDestruction, bool, error) {
	var row sqlcgen.KeyDestruction
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetKeyDestruction(ctx, sqlcgen.GetKeyDestructionParams{TenantID: tenantID, KeyName: keyName})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.KeyDestruction{}, false, nil
	}
	return keyDestruction(row), err == nil, err
}

func (s *Store) InsertKeyDestruction(ctx context.Context, r lifecycle.KeyDestruction) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.InsertKeyDestruction(ctx, sqlcgen.InsertKeyDestructionParams{
			ID: r.ID, TenantID: r.TenantID, KeyPurpose: r.Purpose, KeyName: r.KeyName, Reason: r.Reason, AuthorizedByEventID: r.AuthorizedBy,
			ApprovedAt: r.ApprovedAt, RecordedAt: r.RecordedAt, AuditEventID: r.AuditEvent,
		})
	})
}

func (s *Store) SetKeyDestructionAudit(ctx context.Context, id, auditEventID uuid.UUID) error {
	_, err := s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.SetKeyDestructionAuditEvent(ctx, sqlcgen.SetKeyDestructionAuditEventParams{ID: id, AuditEventID: auditEventID})
	})
	return err
}

func (s *Store) TenantKeyDestructions(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.KeyDestruction, error) {
	var rows []sqlcgen.KeyDestruction
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListTenantKeyDestructions(ctx, tenantID)
		return e
	})
	out := make([]lifecycle.KeyDestruction, len(rows))
	for i, r := range rows {
		out[i] = keyDestruction(r)
	}
	return out, err
}

func (s *Store) RecordKeyAttempt(ctx context.Context, id uuid.UUID, at time.Time, result, errClass string) error {
	var class *string
	if errClass != "" {
		class = &errClass
	}
	_, err := s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.RecordKeyAttempt(ctx, sqlcgen.RecordKeyAttemptParams{
			ID: id, AttemptedAt: pg.Timestamp(&at), Result: pg.Text(&result), ErrorClass: pg.Text(class),
		})
	})
	return err
}

func (s *Store) SetKeyDestroyedEvent(ctx context.Context, id, eventID uuid.UUID) (bool, error) {
	return s.changed(ctx, func(q *sqlcgen.Queries) (int64, error) {
		return q.SetKeyDestroyedEvent(ctx, sqlcgen.SetKeyDestroyedEventParams{ID: id, DestroyedEventID: pg.UUID(&eventID)})
	})
}

func (s *Store) KeyDestructions(ctx context.Context, after uuid.UUID, limit int) ([]lifecycle.KeyDestruction, error) {
	var rows []sqlcgen.KeyDestruction
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListKeyDestructions(ctx, sqlcgen.ListKeyDestructionsParams{AfterID: after, Batch: int32(limit)}) //nolint:gosec // a configured batch size
		return e
	})
	out := make([]lifecycle.KeyDestruction, len(rows))
	for i, r := range rows {
		out[i] = keyDestruction(r)
	}
	return out, err
}

// RegisterPage reads the destruction register under the application role, which may read only the columns the
// register read answers (LLD §5.2.1.12.8).
func (s *Store) RegisterPage(ctx context.Context, changedAfter time.Time, after *uuid.UUID, limit int) ([]portlc.RegisterRow, error) {
	var rows []sqlcgen.PageKeyDestructionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.PageKeyDestructions(ctx, sqlcgen.PageKeyDestructionsParams{
			ChangedAfter: changedAfter, CursorID: pg.UUID(after), PageSize: int32(limit), //nolint:gosec // at most 501
		})
		return e
	})
	out := make([]portlc.RegisterRow, len(rows))
	for i, r := range rows {
		out[i] = portlc.RegisterRow{
			ID: r.ID, TenantID: r.DepartedTenantID, Purpose: r.KeyPurpose, ApprovedAt: r.ApprovedAt, DestroyedAt: pg.FromTimestamp(r.DestroyedAt),
		}
	}
	return out, err
}

// The outbox table belongs to the events library, so its reads are not sqlc queries (§8.4). Reads of it are allowed.
func (s *Store) LastOutboxEvent(ctx context.Context, tenantID uuid.UUID, eventType string) (uuid.UUID, error) {
	var id uuid.UUID
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error {
		return db.QueryRow(ctx, `SELECT id FROM outbox_events WHERE tenant_id = $1 AND event_type = $2 ORDER BY ordering_seq DESC NULLS LAST, created_at DESC, id DESC LIMIT 1`,
			tenantID.String(), eventType).Scan(&id)
	})
	return id, err
}

func (s *Store) TendersWithoutPurgeEvent(ctx context.Context, tenantID uuid.UUID, limit int) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error {
		rows, err := db.Query(ctx, `SELECT t.id FROM tender t WHERE t.tenant_id = $1
			AND NOT EXISTS (SELECT 1 FROM outbox_events o WHERE o.event_type = 'TenderPurged' AND o.ordering_key = t.id::text)
			ORDER BY t.id LIMIT $2`, tenantID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Store) UnpublishedPurgeEvents(ctx context.Context, tenantID uuid.UUID) (int, error) {
	var n int
	err := pg.Exec(ctx, s.pool, func(db pg.DBTX) error {
		return db.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = 'TenderPurged' AND published_at IS NULL`,
			tenantID.String()).Scan(&n)
	})
	return n, err
}

func (s *Store) TenderIDs(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListDepartureTenderIDs(ctx, sqlcgen.ListDepartureTenderIDsParams{TenantID: tenantID, AfterID: after, Batch: int32(limit)}) //nolint:gosec // a configured batch size
		return e
	})
	return out, err
}

func (s *Store) PurgeTender(ctx context.Context, tenantID, tenderID uuid.UUID) (map[string]int64, bool, error) {
	counts := map[string]int64{}
	found := true
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		if _, err := q.LockTenderForDeparture(ctx, sqlcgen.LockTenderForDepartureParams{TenantID: tenantID, TenderID: tenderID}); err != nil {
			if errors.Is(err, pgcommon.ErrNoRows) {
				found = false
				return nil
			}
			return fmt.Errorf("lock tender: %w", err)
		}
		return purgeRows(ctx, q, tenantID, tenderID, counts)
	})
	return counts, found, err
}

// tenantPurges are the deletes of what a tenant holds beside its Tenders, in an order the foreign keys allow: the settings
// row names a waiver, an outcome record names a client, and nothing names the rest (§19.6 destruction step 6).
var tenantPurges = []struct {
	table string
	run   func(q *sqlcgen.Queries, ctx context.Context, tenant uuid.UUID) (int64, error) //nolint:revive // a method expression takes its receiver first
}{
	{"document_version", (*sqlcgen.Queries).DeleteTenantLevelDocumentVersions},
	{"scan_request", (*sqlcgen.Queries).DeleteTenantScanRequests},
	{"terminal_failure", (*sqlcgen.Queries).DeleteTenantTerminalFailures},
	{"handover_file_link", (*sqlcgen.Queries).DeleteTenantHandoverFileLinks},
	{"handover", (*sqlcgen.Queries).DeleteTenantHandovers},
	{"privacy_request", (*sqlcgen.Queries).DeleteTenantPrivacyRequests},
	{"idempotency_key", (*sqlcgen.Queries).DeleteTenantIdempotencyKeys},
	{"drafting_preference", (*sqlcgen.Queries).DeleteTenantDraftingPreferences},
	{"stage_workflow_binding", (*sqlcgen.Queries).DeleteTenantWorkflowBindings},
	{"tender_outcome", (*sqlcgen.Queries).DeleteTenantTenderOutcomes},
	{"client_copy", (*sqlcgen.Queries).DeleteTenantClientCopies},
	{"vendor_copy", (*sqlcgen.Queries).DeleteTenantVendorCopies},
	{"library_item_copy", (*sqlcgen.Queries).DeleteTenantLibraryItemCopies},
	{"company_copy_state", (*sqlcgen.Queries).DeleteTenantCopyState},
	{"tenant_settings", (*sqlcgen.Queries).DeleteTenantSettings},
	{"two_person_rule_waiver", (*sqlcgen.Queries).DeleteTenantWaivers},
	{"evidence_entry_text", (*sqlcgen.Queries).DeleteTenantEvidenceText},
	{"evidence_log", (*sqlcgen.Queries).DeleteTenantEvidenceLog},
	{"integrity_check", (*sqlcgen.Queries).DeleteTenantIntegrityChecks},
	{"chain_head", (*sqlcgen.Queries).DeleteTenantChainHeads},
}

func (s *Store) PurgeTenantRows(ctx context.Context, tenantID uuid.UUID) (map[string]int64, error) {
	counts := map[string]int64{}
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		for _, p := range tenantPurges {
			n, err := p.run(q, ctx, tenantID)
			if err != nil {
				return fmt.Errorf("purge %s: %w", p.table, err)
			}
			if n > 0 {
				counts[p.table] = n
			}
		}
		return nil
	})
	return counts, err
}
