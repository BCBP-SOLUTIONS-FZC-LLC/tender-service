package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	departureJob       = "departure"
	departureBatch     = 20
	departureTenders   = 100
	departurePurgeSets = 200
)

// TenantDeleter deletes a tenant's data at a peer.
type TenantDeleter = portlc.TenantDeleter

// ExportBuild writes a tenant's export and answers its parts and the manifest's SHA-256.
type ExportBuild interface {
	Build(ctx context.Context, tenantID, exportID uuid.UUID) ([]lifecycle.ExportPart, string, error)
}

type DepartureDeps struct {
	Tx          port.Transactor
	Store       portlc.DepartureStore
	Destruction portlc.DestructionStore
	Contacts    portlc.OwnerContacts
	Crypto      port.Encrypter
	Builder     ExportBuild
	// Objects and Replica delete under a prefix in the primary and the replica buckets; Replica may be nil.
	Objects port.TenantObjects
	Replica port.TenantObjects
	// Deleters are the peers' deletions of step 2, in the order they run.
	Deleters []TenantDeleter
	Keys     portlc.KeyDestroyer
	Cache    port.TenantCache
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Log      port.Logger
	Metrics  portlc.DepartureMetrics
	// Window is how long after the window opened the emailed link lasts.
	Window time.Duration
	Batch  int
}

// Departure carries each departing tenant from an open window to the destruction of its data (§19.6).
type Departure struct {
	d     DepartureDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewDeparture(d DepartureDeps) *Departure {
	if d.Batch <= 0 {
		d.Batch = departureBatch
	}
	if d.Metrics == nil {
		d.Metrics = nopDepartureMetrics{}
	}
	return &Departure{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

type nopDepartureMetrics struct{}

func (nopDepartureMetrics) DepartureStepAge(string, time.Duration) {}
func (nopDepartureMetrics) DestroyedKeyFound()                     {}

// Run drives each tenant with work through as many steps as it can. A tenant whose step fails is left for the next run and
// does not hold up the others. Each tenant's attempt is noted before its step, so the store lists a tenant that fails on
// every run after the ones not yet tried and a batch is never filled by the same tenants. It answers the number of tenants it
// moved forward.
func (j *Departure) Run(ctx context.Context) (int, error) {
	j.refreshAges(ctx)
	work, err := j.d.Store.WithWork(ctx, j.d.Batch)
	if err != nil {
		return 0, fmt.Errorf("departures with work: %w", err)
	}
	var errs []error
	done := 0
	for _, dep := range work {
		if err := j.d.Store.NoteAttempt(ctx, dep.TenantID, j.now()); err != nil {
			j.d.Log.Error("departure attempt not noted", map[string]any{"cronjob": departureJob, "tenant_id": dep.TenantID.String(), "error": err.Error()})
		}
		if err := j.process(ctx, dep); err != nil {
			port.ItemResult(ctx, port.ItemRetry)
			j.d.Log.Error("departure step failed", map[string]any{"cronjob": departureJob, "tenant_id": dep.TenantID.String(), "state": dep.State, "error": err.Error()})
			errs = append(errs, fmt.Errorf("tenant %s: %w", dep.TenantID, err))
			continue
		}
		done++
	}
	return done, errors.Join(errs...)
}

// refreshAges sets the gauge of the oldest departure per step, so a stuck departure alerts (§13.4). Absent steps read zero.
func (j *Departure) refreshAges(ctx context.Context) {
	ages, err := j.d.Store.WorkAges(ctx)
	if err != nil {
		j.d.Log.Error("departure ages not read", map[string]any{"cronjob": departureJob, "error": err.Error()})
		return
	}
	for _, step := range []string{"export", "destruction", "cleanup"} {
		j.d.Metrics.DepartureStepAge(step, ages[step])
	}
}

func (j *Departure) process(ctx context.Context, d lifecycle.Departure) error {
	switch d.State {
	case lifecycle.DepartureWindowOpen:
		return j.export(ctx, d)
	case lifecycle.DepartureClosed:
		return j.cleanup(ctx, d)
	case lifecycle.DepartureDestroying:
		return j.destroy(ctx, d)
	}
	return nil
}

// export records the Owner's address, builds the export and offers it (§19.6 export, trigger rows 1 and 2). The address is
// read first, so a failed IAM read stops before the costly build.
func (j *Departure) export(ctx context.Context, d lifecycle.Departure) error {
	if d.Protected == "" {
		email, err := j.d.Contacts.OwnerEmail(ctx, d.TenantID)
		if err != nil {
			return fmt.Errorf("owner contact: %w", err)
		}
		cipher, err := j.d.Crypto.Encrypt(ctx, d.TenantID, lifecycle.DepartureTable, d.TenantID, []byte(email))
		if err != nil {
			return fmt.Errorf("encrypt owner contact: %w", err)
		}
		if _, err := j.d.Store.SetContact(ctx, d.TenantID, cipher); err != nil {
			return err
		}
	}
	var exportID uuid.UUID
	if d.ExportID != nil {
		exportID = *d.ExportID
	} else {
		// A window reopened from a closed one starts with no export, and the objects of the earlier one may be left under the
		// prefix: the new build names its parts by number, so a shorter export would leave the old tail beside it (§19.6).
		if err := j.deleteExportObjects(ctx, d.TenantID); err != nil {
			return err
		}
		exportID = j.newID()
		started, err := j.d.Store.StartExport(ctx, d.TenantID, exportID)
		if err != nil || !started {
			return err
		}
	}
	parts, manifestSHA, err := j.d.Builder.Build(ctx, d.TenantID, exportID)
	if err != nil {
		return fmt.Errorf("build export: %w", err)
	}
	opened := d.WindowOpenedAt
	if opened == nil {
		now := j.now()
		opened = &now
	}
	return j.d.Tx.RunInTenantTx(ctx, d.TenantID, func(ctx context.Context) error {
		ready, err := j.d.Store.MarkExportReady(ctx, d.TenantID, exportID, j.now(), parts, manifestSHA)
		if err != nil || !ready {
			return err
		}
		if _, err := j.d.Evidence.Append(ctx, j.moved(d.TenantID, lifecycle.DepartureWindowOpen, lifecycle.DepartureExportReady, lifecycle.CauseExportBuilt)); err != nil {
			return err
		}
		return j.d.Outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventTenantExportReady, TenantID: d.TenantID, OrderingKey: d.TenantID, Subject: exportID.String(),
			Payload: lifecycle.ExportReadyEvent(exportID, opened.Add(j.d.Window), len(parts)), Job: departureJob,
		})
	})
}

func (j *Departure) moved(tenantID uuid.UUID, from, to, cause string) evidence.Draft {
	return evidence.Draft{
		ID: j.newID(), TenantID: tenantID, ChainKey: tenantID, OccurredAt: j.now(), EntryType: lifecycle.EntryTenantDepartureMoved,
		Actor: evidence.JobActor(departureJob), Payload: lifecycle.DepartureMovedFacts(from, to, cause),
	}
}

// cleanup deletes the export objects of a window that closed because the tenant continued (§19.6 trigger row 4).
func (j *Departure) cleanup(ctx context.Context, d lifecycle.Departure) error {
	if d.ExportID == nil {
		return nil
	}
	if err := j.deleteExportObjects(ctx, d.TenantID); err != nil {
		return err
	}
	_, err := j.d.Store.ClearExport(ctx, d.TenantID)
	return err
}

func (j *Departure) deleteExportObjects(ctx context.Context, tenantID uuid.UUID) error {
	prefix := lifecycle.ExportPrefix(tenantID)
	for _, objects := range j.buckets() {
		if err := objects.DeleteDocumentPrefix(ctx, prefix); err != nil {
			return fmt.Errorf("delete export objects: %w", err)
		}
	}
	return nil
}

func (j *Departure) buckets() []port.TenantObjects {
	out := []port.TenantObjects{j.d.Objects}
	if j.d.Replica != nil {
		out = append(out, j.d.Replica)
	}
	return out
}

// destroy runs the steps after the last completed one. A failed step stops the run; a step that stops without failing
// leaves itself for the next run (§19.6 destruction).
func (j *Departure) destroy(ctx context.Context, d lifecycle.Departure) error {
	for step := d.DestructionStep + 1; step <= lifecycle.DestructionSteps; step++ {
		wait, err := j.step(ctx, d, step)
		if err != nil {
			return fmt.Errorf("destruction step %d: %w", step, err)
		}
		if wait {
			j.d.Log.Info("destruction waits", map[string]any{"cronjob": departureJob, "tenant_id": d.TenantID.String(), "step": step})
			return nil
		}
		if step == lifecycle.DestructionSteps {
			_, err = j.d.Store.MarkDestroyed(ctx, d.TenantID, j.now())
			return err
		}
		if ok, err := j.d.Store.SetDestructionStep(ctx, d.TenantID, step); err != nil || !ok {
			return err
		}
	}
	return nil
}

func (j *Departure) step(ctx context.Context, d lifecycle.Departure, step int) (wait bool, err error) {
	tenantID := d.TenantID
	switch step {
	case 1:
		return false, j.register(ctx, d)
	case 2:
		for _, del := range j.d.Deleters {
			if err := del.DeleteTenantData(ctx, tenantID); err != nil {
				return false, err
			}
		}
		return false, nil
	case 3:
		return j.purgeEvents(ctx, tenantID)
	case 4:
		return false, j.destroyKeys(ctx, d)
	case 5:
		return false, j.deleteObjects(ctx, tenantID)
	case 6:
		return false, j.deleteRows(ctx, tenantID)
	case 7:
		return false, j.d.Cache.DeleteTenant(ctx, tenantID)
	}
	return false, nil
}

// errNoAuthorisingEvent is a destroying departure with no TenantMembershipsPurged envelope: no register row is written
// and no key destroyed without the event that authorises it (§19.6 step 1).
var errNoAuthorisingEvent = errors.New("departure: the destruction has no authorising event")

// errRegisterMismatch is a register that does not hold this departure's two rows: no key is destroyed on it (§19.6 step 4).
var errRegisterMismatch = errors.New("departure: the destruction register does not match the departure")

// register inserts one register row per key and, for each row the insert made, enqueues TenderTenantKeyDestructionAuthorized
// and names its envelope on the row, in one transaction before anything is destroyed (§19.6 step 1, §20.4 rule 4). The
// key's unique row is the check, so a re-run, or a run beside this one, publishes no second event.
func (j *Departure) register(ctx context.Context, d lifecycle.Departure) error {
	tenantID := d.TenantID
	if d.PurgedEventID == nil {
		return errNoAuthorisingEvent
	}
	names := j.d.Keys.KeyNames(tenantID)
	at := j.now()
	return j.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		for _, purpose := range []string{lifecycle.KeyPurposeRecords, lifecycle.KeyPurposeDocuments} {
			row := lifecycle.KeyDestruction{
				ID: j.newID(), TenantID: tenantID, Purpose: purpose, KeyName: names[purpose], Reason: lifecycle.ReasonTenantDeparture,
				AuthorizedBy: *d.PurgedEventID, ApprovedAt: at, RecordedAt: at,
			}
			inserted, err := j.d.Destruction.InsertKeyDestruction(ctx, row)
			if err != nil {
				return err
			}
			if !inserted {
				continue
			}
			if err := j.d.Outbox.Enqueue(ctx, port.Event{
				Type: lifecycle.EventTenantKeyDestructionAuthorized, TenantID: tenantID, OrderingKey: tenantID, Subject: row.KeyName,
				Payload: lifecycle.KeyDestructionAuthorizedEvent(row), Job: departureJob,
			}); err != nil {
				return err
			}
			audit, err := j.d.Destruction.LastOutboxEvent(ctx, tenantID, lifecycle.EventTenantKeyDestructionAuthorized)
			if err != nil {
				return err
			}
			if err := j.d.Destruction.SetKeyDestructionAudit(ctx, row.ID, audit); err != nil {
				return err
			}
		}
		return nil
	})
}

// purgeEvents enqueues TenderPurged for each Tender that has none and answers wait while any of the tenant's has not been
// published, so the next run resumes here (§19.6 step 3). Each batch is listed in the transaction that enqueues it, under
// the lock of the tenant's departure row, so a run beside this one lists what this one enqueued.
func (j *Departure) purgeEvents(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	for {
		enqueued := 0
		err := j.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
			enqueued = 0
			if _, err := j.d.Store.LockDeparture(ctx, tenantID); err != nil {
				return err
			}
			ids, err := j.d.Destruction.TendersWithoutPurgeEvent(ctx, tenantID, departurePurgeSets)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := j.d.Outbox.Enqueue(ctx, port.Event{
					Type: lifecycle.EventPurged, TenantID: tenantID, OrderingKey: id, Subject: id.String(),
					Payload: lifecycle.PurgedEvent(id), Job: departureJob,
				}); err != nil {
					return err
				}
			}
			enqueued = len(ids)
			return nil
		})
		if err != nil {
			return false, err
		}
		if enqueued == 0 {
			break
		}
	}
	pending, err := j.d.Destruction.UnpublishedPurgeEvents(ctx, tenantID)
	return pending > 0, err
}

// destroyKeys destroys both keys through the library, the erasure key first, and records every attempt on its row. Only
// when both rows are confirmed does one transaction enqueue TenderTenantKeyDestroyed per key and name it on the row
// (§19.6 step 4). A run that stops between the keys resumes at the unconfirmed one: a key already absent counts as deleted.
func (j *Departure) destroyKeys(ctx context.Context, d lifecycle.Departure) error {
	tenantID := d.TenantID
	if d.PurgedEventID == nil {
		return errNoAuthorisingEvent
	}
	rows, err := j.d.Destruction.TenantKeyDestructions(ctx, tenantID)
	if err != nil {
		return err
	}
	if len(rows) != 2 {
		return errRegisterMismatch
	}
	for _, r := range rows {
		if r.TenantID != tenantID || r.AuthorizedBy != *d.PurgedEventID {
			return errRegisterMismatch
		}
	}
	got, destroyErr := j.d.Keys.Destroy(ctx, tenantID, rows)
	for _, o := range got {
		if !o.Reached() {
			continue
		}
		at := o.ConfirmedAt
		if at.IsZero() {
			at = j.now()
		}
		if err := j.d.Destruction.RecordKeyAttempt(ctx, o.RowID, at, o.Result(), o.ErrClass); err != nil {
			return errors.Join(destroyErr, err)
		}
	}
	if destroyErr != nil {
		return destroyErr
	}
	return j.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		rows, err := j.d.Destruction.TenantKeyDestructions(ctx, tenantID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.DestroyedAt == nil {
				return errRegisterMismatch
			}
		}
		for _, r := range rows {
			if r.DestroyedEvent != nil {
				continue
			}
			if err := j.d.Outbox.Enqueue(ctx, port.Event{
				Type: lifecycle.EventTenantKeyDestroyed, TenantID: tenantID, OrderingKey: tenantID, Subject: r.KeyName,
				Payload: lifecycle.KeyDestroyedRowEvent(r, *r.DestroyedAt), Job: departureJob,
			}); err != nil {
				return err
			}
			id, err := j.d.Destruction.LastOutboxEvent(ctx, tenantID, lifecycle.EventTenantKeyDestroyed)
			if err != nil {
				return err
			}
			if _, err := j.d.Destruction.SetKeyDestroyedEvent(ctx, r.ID, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteObjects deletes every version under the tenant's prefixes, the staging one included, in the primary and replica
// buckets. A sealed version under its lock stays, and the bucket's lifecycle rule removes it (§19.6 step 5).
func (j *Departure) deleteObjects(ctx context.Context, tenantID uuid.UUID) error {
	prefix := lifecycle.TenantPrefix(tenantID)
	for _, objects := range j.buckets() {
		for _, p := range []string{prefix, lifecycle.StagingPrefix(tenantID)} {
			if err := objects.DeleteDocumentPrefix(ctx, p); err != nil {
				return fmt.Errorf("delete document objects: %w", err)
			}
		}
		if _, err := objects.DeleteSealedPrefix(ctx, prefix); err != nil {
			return fmt.Errorf("delete sealed objects: %w", err)
		}
	}
	return nil
}

// deleteRows deletes each Tender's rows in one transaction per Tender, then the tenant's own rows (§19.6 step 6). The
// TenderPurged entry of the retention purge is not written, since the chain it would sit on goes in the same step.
func (j *Departure) deleteRows(ctx context.Context, tenantID uuid.UUID) error {
	after := uuid.Nil
	for {
		ids, err := j.d.Destruction.TenderIDs(ctx, tenantID, after, departureTenders)
		if err != nil {
			return err
		}
		for _, id := range ids {
			err := j.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
				_, _, err := j.d.Destruction.PurgeTender(ctx, tenantID, id)
				return err
			})
			if err != nil {
				return fmt.Errorf("purge tender %s: %w", id, err)
			}
		}
		if len(ids) < departureTenders {
			break
		}
		after = ids[len(ids)-1]
	}
	return j.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		_, err := j.d.Destruction.PurgeTenantRows(ctx, tenantID)
		return err
	})
}
