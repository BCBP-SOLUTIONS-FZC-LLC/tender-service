package lifecycle

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	// replayListed bounds the entries one report names for each finding.
	replayListed = 50
	// replayLookback starts the Audit Log read before the restore point, because an event's time is set before the
	// transaction that writes it commits. Every replay is idempotent, so the overlap is harmless (§20.6).
	replayLookback = 5 * time.Minute

	auditRestricted       = "tender.restricted"
	auditErasureRequested = "tender.erasure.requested"
	auditErasureApplied   = "tender.erasure.applied"
	auditKeyAuthorized    = "tender.tenant_key.destruction_authorized"
	auditKeyDestroyed     = "tender.tenant_key.destroyed"
)

var auditEntryTypes = []string{auditRestricted, auditErasureRequested, auditErasureApplied, auditKeyAuthorized, auditKeyDestroyed}

// ReplayFinding is an Audit Log entry the replay could not resolve: the request or Tender it names, else the entry's own
// id, and the reason.
type ReplayFinding struct {
	ID     string
	Reason string
}

// LostDeparture is a key destruction the Audit Log holds after the restore point, authorised or confirmed. The operator
// runs the destruction again (§20.4).
type LostDeparture struct {
	EntryID    string
	KeyName    string
	RecordedAt string
}

type auditReplay struct {
	audit  portlc.AuditLog
	store  portlc.RestoreReplayStore
	outbox port.Outbox
	hooks  []RestrictedHook
}

// WithAuditLog replays what the restore lost from the Audit Log: restrictions and erasure requests, and lists the
// erasures and departures it cannot resolve (§20.6 rows IAM, and Erasures and departures).
func (r *Restore) WithAuditLog(a portlc.AuditLog, s portlc.RestoreReplayStore, o port.Outbox, hooks ...RestrictedHook) *Restore {
	r.replay = &auditReplay{audit: a, store: s, outbox: o, hooks: hooks}
	return r
}

// replayAudit runs on every run, so a run that stopped part way is finished by the next. An entry that cannot be
// replayed is listed and the others go on. A failed read or write fails the tenant, and the entries after it still run
// (§20.6).
func (r *Restore) replayAudit(ctx context.Context, rep *RestoreReport, point time.Time) error {
	if r.replay == nil {
		return nil
	}
	entries, err := r.replay.audit.TenantEntries(ctx, rep.TenantID, point.Add(-replayLookback), auditEntryTypes)
	if err != nil {
		rep.AuditLogUnreadable, rep.AuditLogUnreadableReason = true, err.Error()
		return err
	}
	listDepartures(rep, entries)
	return errors.Join(
		r.replayRestrictions(ctx, rep, entries),
		r.replayErasureRequests(ctx, rep, entries),
		r.checkAppliedErasures(ctx, rep, entries),
	)
}

func listed[T any](list *[]T, v T) {
	if len(*list) < replayListed {
		*list = append(*list, v)
	}
}

type restrictOutcome int

const (
	restrictSkipped restrictOutcome = iota
	restrictApplied
	restrictMissing
)

func (r *Restore) replayRestrictions(ctx context.Context, rep *RestoreReport, entries []portlc.AuditEntry) error {
	var errs []error
	seen := map[uuid.UUID]bool{}
	for _, e := range entries {
		if e.EntryType != auditRestricted {
			continue
		}
		var p struct {
			TenderID *uuid.UUID `json:"tender_id"`
		}
		if json.Unmarshal(e.Metadata, &p) != nil || p.TenderID == nil || *p.TenderID == uuid.Nil {
			rep.RestrictionsNotReplayed++
			listed(&rep.RestrictionsListed, ReplayFinding{ID: e.ID, Reason: "the payload has no tender_id"})
			continue
		}
		tenderID := *p.TenderID
		if seen[tenderID] {
			continue
		}
		seen[tenderID] = true
		outcome, err := r.restrictOne(ctx, rep.TenantID, tenderID)
		switch {
		case err != nil:
			errs = append(errs, err)
		case outcome == restrictApplied:
			rep.RestrictionsReplayed++
		case outcome == restrictMissing:
			rep.RestrictionsNotReplayed++
			listed(&rep.RestrictionsListed, ReplayFinding{ID: tenderID.String(), Reason: "the Tender does not exist"})
		}
	}
	return errors.Join(errs...)
}

// restrictOne restricts the Tender with the effects of Restriction.apply and no retained grant. Grants live in the Tender
// ACL Service and need no repair (§20.6 rule 1).
func (r *Restore) restrictOne(ctx context.Context, tenantID, tenderID uuid.UUID) (restrictOutcome, error) {
	outcome := restrictSkipped
	s := r.replay.store
	err := r.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		outcome = restrictSkipped
		before, err := s.GetForUpdate(ctx, tenantID, tenderID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			outcome = restrictMissing
			return nil
		}
		if err != nil || before.Restricted {
			return err
		}
		after, changed, err := s.Restrict(ctx, tenantID, tenderID)
		if err != nil || !changed {
			return err
		}
		e, err := r.appendEntry(ctx, tenantID, tenderID, lifecycle.EntryRestricted,
			map[string]any{"tender_id": tenderID, "departments_version": after.DepartmentsVersion, "retained_count": 0})
		if err != nil {
			return err
		}
		for _, dep := range before.SharedDepartmentIDs {
			if _, err := r.appendEntry(ctx, tenantID, tenderID, lifecycle.EntryUnshared,
				map[string]any{"tender_id": tenderID, "department_id": dep, "departments_version": after.DepartmentsVersion}); err != nil {
				return err
			}
		}
		for _, h := range r.replay.hooks {
			if err := h.OnTenderRestricted(ctx, tenantID, tenderID, e.Seq); err != nil {
				return err
			}
		}
		working, err := s.WorkingDepartments(ctx, tenantID, tenderID)
		if err != nil {
			return err
		}
		events := restrictionEvents(tenantID, tenderID, after, working, e.Seq)
		for i := range events {
			events[i].Job = restoreJob
		}
		if err := r.replay.outbox.Enqueue(ctx, events...); err != nil {
			return err
		}
		outcome = restrictApplied
		return nil
	})
	return outcome, err
}

func (r *Restore) appendEntry(ctx context.Context, tenantID, chainKey uuid.UUID, entryType string, facts map[string]any) (evidence.Entry, error) {
	return r.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: tenantID, ChainKey: chainKey, OccurredAt: r.now().UTC(), EntryType: entryType,
		Actor: evidence.JobActor(restoreJob), Payload: facts,
	})
}

// requestID reads the request id of a payload, else names the entry.
func requestID(e portlc.AuditEntry) string {
	var p struct {
		RequestID *uuid.UUID `json:"request_id"`
	}
	if json.Unmarshal(e.Metadata, &p) == nil && p.RequestID != nil && *p.RequestID != uuid.Nil {
		return p.RequestID.String()
	}
	return e.ID
}

func (r *Restore) replayErasureRequests(ctx context.Context, rep *RestoreReport, entries []portlc.AuditEntry) error {
	var errs []error
	seen := map[string]bool{}
	for _, e := range entries {
		if e.EntryType != auditErasureRequested {
			continue
		}
		id := requestID(e)
		if seen[id] {
			continue
		}
		seen[id] = true
		req, err := lifecycle.ParseErasureRequested(rep.TenantID, e.Metadata)
		if err != nil {
			r.notFiled(rep, id, err.Error())
			continue
		}
		reason, filed, err := r.fileErasure(ctx, rep.TenantID, req)
		switch {
		case err != nil:
			errs = append(errs, err)
		case filed:
			rep.ErasureRequestsReplayed++
		case reason != "":
			r.notFiled(rep, id, reason)
		}
	}
	return errors.Join(errs...)
}

func (r *Restore) notFiled(rep *RestoreReport, id, reason string) {
	rep.ErasureRequestsNotReplayed++
	listed(&rep.ErasureRequestsListed, ReplayFinding{ID: id, Reason: reason})
}

// fileErasure writes a request the restored database lacks, pending, so the erasure job applies it (§19.4). A document
// version request whose Tender or version is gone cannot be written, because the table's keys name them. The entry
// carries no auth_time, as no person's call filed it.
func (r *Restore) fileErasure(ctx context.Context, tenantID uuid.UUID, req lifecycle.PrivacyRequest) (reason string, filed bool, err error) {
	s := r.replay.store
	err = r.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		reason, filed = "", false
		_, err := s.PrivacyRequest(ctx, tenantID, req.ID)
		if err == nil || !errors.Is(err, lifecycle.ErrNotFound) {
			return err
		}
		if req.SubjectKind == lifecycle.SubjectDocumentVersion {
			exists, err := s.TenderExists(ctx, tenantID, *req.TenderID)
			if err != nil {
				return err
			}
			if !exists {
				reason = "the Tender does not exist"
				return nil
			}
			_, found, err := s.VersionCited(ctx, tenantID, *req.TenderID, *req.DocumentVersionID)
			if err != nil {
				return err
			}
			if !found {
				reason = "the document version does not exist"
				return nil
			}
		}
		stored, err := s.InsertPrivacyRequest(ctx, req)
		if err != nil {
			return err
		}
		if _, err := r.appendEntry(ctx, tenantID, tenantID, lifecycle.EntryErasureRequested, lifecycle.ErasureRequestedFacts(stored, "")); err != nil {
			return err
		}
		if err := r.replay.outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventErasureRequested, TenantID: tenantID, OrderingKey: tenantID, Subject: tenantID.String(),
			Payload: lifecycle.ErasureRequestedEvent(stored), Job: restoreJob,
		}); err != nil {
			return err
		}
		filed = true
		return nil
	})
	return reason, filed, err
}

// checkAppliedErasures lists the applied erasures whose request the database does not hold. A request that exists is
// pending, and the erasure job applies it, or it is completed (§20.6).
func (r *Restore) checkAppliedErasures(ctx context.Context, rep *RestoreReport, entries []portlc.AuditEntry) error {
	var errs []error
	seen := map[uuid.UUID]bool{}
	for _, e := range entries {
		if e.EntryType != auditErasureApplied {
			continue
		}
		var p struct {
			RequestID *uuid.UUID `json:"request_id"`
		}
		if json.Unmarshal(e.Metadata, &p) != nil || p.RequestID == nil || *p.RequestID == uuid.Nil {
			rep.ErasuresUnresolved++
			listed(&rep.ErasuresListed, ReplayFinding{ID: e.ID, Reason: "the payload has no request_id"})
			continue
		}
		id := *p.RequestID
		if seen[id] {
			continue
		}
		seen[id] = true
		var found bool
		err := r.tx.RunInTenantTx(ctx, rep.TenantID, func(ctx context.Context) error {
			_, err := r.replay.store.PrivacyRequest(ctx, rep.TenantID, id)
			found = err == nil
			if errors.Is(err, lifecycle.ErrNotFound) {
				return nil
			}
			return err
		})
		switch {
		case err != nil:
			errs = append(errs, err)
		case !found:
			rep.ErasuresUnresolved++
			listed(&rep.ErasuresListed, ReplayFinding{ID: id.String(), Reason: "the database holds no request"})
		}
	}
	return errors.Join(errs...)
}

// listDepartures names the key destructions after the restore point. The operator runs each again (§20.4); the job
// destroys no key.
// A key is listed once, from its confirmation where the log holds one.
func listDepartures(rep *RestoreReport, entries []portlc.AuditEntry) {
	var lost []LostDeparture
	byKey, confirmed := map[string]int{}, map[string]bool{}
	for _, e := range entries {
		if e.EntryType != auditKeyAuthorized && e.EntryType != auditKeyDestroyed {
			continue
		}
		var p struct {
			KeyName     string `json:"key_name"`
			ApprovedAt  string `json:"approved_at"`
			DestroyedAt string `json:"destroyed_at"`
		}
		_ = json.Unmarshal(e.Metadata, &p)
		d := LostDeparture{EntryID: e.ID, KeyName: p.KeyName,
			RecordedAt: cmp.Or(p.DestroyedAt, p.ApprovedAt, e.OccurredAt.UTC().Format(time.RFC3339))}
		i, known := byKey[p.KeyName]
		if p.KeyName == "" || !known {
			byKey[p.KeyName] = len(lost)
			lost = append(lost, d)
		} else if e.EntryType == auditKeyDestroyed && !confirmed[p.KeyName] {
			lost[i] = d
		}
		confirmed[p.KeyName] = confirmed[p.KeyName] || e.EntryType == auditKeyDestroyed
	}
	for _, d := range lost {
		rep.Departures++
		listed(&rep.DeparturesListed, d)
	}
}
