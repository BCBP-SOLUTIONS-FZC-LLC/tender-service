package commercial

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	securityJob             = "deadline"
	deadlineSecurityGapKind = "security_coverage_gap"
)

// errNoRecipients stops a warning whose Tender names no one to tell, because Notification drops an empty list (§6.2.1.16).
var errNoRecipients = errors.New("the Tender has no recipient for the warning")

type SecurityDeadlineDeps struct {
	Tx        port.Transactor
	Store     portcomm.SecurityStore
	Deadlines portcomm.SecurityDeadlineStore
	Tenders   portlc.TenderAccess
	Evidence  port.EvidenceLog
	Outbox    port.OnceOutbox
	Log       port.Logger
	Batch     int
	Lease     time.Duration
}

// SecurityDeadlines is the security part of the 5-minute deadline job (§7.6.4).
type SecurityDeadlines struct {
	d     SecurityDeadlineDeps
	now   func() time.Time
	newID func() uuid.UUID

	metrics port.Metrics
}

func NewSecurityDeadlines(d SecurityDeadlineDeps) *SecurityDeadlines {
	return &SecurityDeadlines{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the job counts the securities it expires (§13.4).
func (j *SecurityDeadlines) WithMetrics(m port.Metrics) *SecurityDeadlines {
	j.metrics = m
	return j
}

func (j *SecurityDeadlines) WithClock(now func() time.Time) *SecurityDeadlines {
	j.now = now
	return j
}

var securityEnvelopeSpace = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tender-service/security-deadline"))

// securityWarningID derives a validity warning's envelope id from the security, the offset and the validity end, so an
// amended validity end gets its own warnings (§7.6.4 step 3).
func securityWarningID(securityID uuid.UUID, warnDays int, validUntil string) uuid.UUID {
	return uuid.NewSHA1(securityEnvelopeSpace, []byte(fmt.Sprintf("validity/%s/%d/%s", securityID, warnDays, validUntil)))
}

// securityGapID derives a coverage-gap warning's envelope id from the security and the day (§7.6.4 step 4).
func securityGapID(securityID uuid.UUID, day string) uuid.UUID {
	return uuid.NewSHA1(securityEnvelopeSpace, []byte(fmt.Sprintf("gap/%s/%s", securityID, day)))
}

// WarnValidity publishes the validity warnings due in the window from the previous pass to now and returns how many it
// published (§7.6.4 steps 1 to 3 and 5).
func (j *SecurityDeadlines) WarnValidity(ctx context.Context) (int, error) {
	until := j.now()
	since := until.Add(-lifecycle.WarningWindow)
	published, failed := 0, 0
	var after *portcomm.SecurityRef
	for {
		page, err := j.d.Deadlines.ClaimWarnings(ctx, since, until, after, j.d.Batch)
		if err != nil {
			return published, err
		}
		for _, w := range page {
			sent, err := j.warn(ctx, w.SecurityRef, func(sec commercial.Security, _ lifecycle.Tender) (warning, bool) {
				if !sec.Status.Expirable() || sec.ValidUntil == nil {
					return warning{}, false
				}
				// The end may have been amended since the claim, so it is judged against the pass window again (§7.6.4
				// steps 2 and 9). An end that is no date goes on to fail.
				if end, err := time.Parse(time.DateOnly, *sec.ValidUntil); err == nil {
					if due := end.AddDate(0, 0, -w.WarnDays); !due.After(since) || due.After(until) {
						return warning{}, false
					}
				}
				return warning{id: securityWarningID(sec.ID, w.WarnDays, *sec.ValidUntil), kind: lifecycle.DeadlineSecurityValidity, warnDays: &w.WarnDays}, true
			})
			j.tally(w.SecurityRef, "security validity warning failed", sent, err, &published, &failed)
		}
		if len(page) < j.d.Batch {
			break
		}
		after = &page[len(page)-1].SecurityRef
	}
	return published, leftOver(failed)
}

// WarnCoverageGaps publishes today's coverage-gap warning of each live security that ends before the date it must cover
// (§7.6.4 step 4).
func (j *SecurityDeadlines) WarnCoverageGaps(ctx context.Context) (int, error) {
	day := j.now().UTC().Format(time.DateOnly)
	published, failed := 0, 0
	var after *portcomm.SecurityRef
	for {
		page, err := j.d.Deadlines.ClaimCoverageGaps(ctx, after, j.d.Batch)
		if err != nil {
			return published, err
		}
		for _, ref := range page {
			sent, err := j.warn(ctx, ref, func(sec commercial.Security, t lifecycle.Tender) (warning, bool) {
				if !sec.Status.Expirable() || t.State.Closed() || !sec.CoverageGap(t.OfferValidUntil) {
					return warning{}, false
				}
				return warning{id: securityGapID(sec.ID, day), kind: deadlineSecurityGapKind}, true
			})
			j.tally(ref, "security coverage gap warning failed", sent, err, &published, &failed)
		}
		if len(page) < j.d.Batch {
			break
		}
		after = &page[len(page)-1]
	}
	return published, leftOver(failed)
}

// Expire moves each security whose validity end has passed to expired and returns how many it moved (§7.6.4 step 6).
func (j *SecurityDeadlines) Expire(ctx context.Context) (int, error) {
	moved, failed := 0, 0
	for {
		page, err := j.d.Deadlines.ClaimExpiries(ctx, j.d.Batch, j.d.Lease)
		if err != nil {
			return moved, err
		}
		for _, ref := range page {
			done, err := j.expire(ctx, ref)
			j.tally(ref, "security expiry failed", done, err, &moved, &failed)
		}
		if len(page) < j.d.Batch {
			break
		}
	}
	return moved, leftOver(failed)
}

func (j *SecurityDeadlines) tally(ref portcomm.SecurityRef, failure string, done bool, err error, count, failed *int) {
	switch {
	case err != nil:
		*failed++
		j.d.Log.Error(failure, map[string]any{
			"cronjob": securityJob, "tenant_id": ref.TenantID.String(), "security_id": ref.SecurityID.String(), "error": err.Error(),
		})
	case done:
		*count++
	}
}

func leftOver(failed int) error {
	if failed > 0 {
		return fmt.Errorf("%d securities left for the next run", failed)
	}
	return nil
}

// warning is what a pass decides about one security: the envelope id and the kind, or nothing to send.
type warning struct {
	id       uuid.UUID
	kind     string
	warnDays *int
}

// warn enqueues one warning in a transaction that locks the Tender and reads the security again, so a security amended
// or moved since the claim is judged as it is now. The grant holders of a restricted Tender are read before that
// transaction, because they come from a peer (§10.2, §6.2.3.1).
func (j *SecurityDeadlines) warn(ctx context.Context, ref portcomm.SecurityRef, decide func(commercial.Security, lifecycle.Tender) (warning, bool)) (bool, error) {
	var t lifecycle.Tender
	found := false
	err := j.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		sec, err := j.d.Store.GetSecurity(ctx, ref.TenantID, ref.SecurityID)
		if errors.Is(err, commercial.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		t, err = j.d.Tenders.Lock(ctx, ref.TenantID, sec.TenderID)
		return err
	})
	if err != nil || !found {
		return false, err
	}
	var holders []uuid.UUID
	if t.Restricted {
		holders = j.d.Tenders.Holders(ctx, t, uuid.Nil)
	}
	sent := false
	err = j.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		sent = false
		locked, err := j.d.Tenders.Lock(ctx, ref.TenantID, t.ID)
		if err != nil {
			return err
		}
		sec, err := j.d.Store.GetSecurity(ctx, ref.TenantID, ref.SecurityID)
		if errors.Is(err, commercial.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		w, ok := decide(sec, locked)
		if !ok {
			return nil
		}
		var working []uuid.UUID
		if !locked.Restricted {
			if working, err = j.d.Tenders.WorkingDepartments(ctx, ref.TenantID, locked.ID); err != nil {
				return err
			}
		}
		recipients := lifecycle.Recipients(locked.Restricted, working, holders)
		if len(recipients) == 0 {
			return errNoRecipients
		}
		due, err := endOfDay(*sec.ValidUntil)
		if err != nil {
			return err
		}
		payload := map[string]any{
			"tender_id": locked.ID, "deadline_kind": w.kind, "due_at": due, "subject_id": sec.ID, "recipients": recipients,
			"occurred_at": j.now().UTC(),
		}
		if w.warnDays != nil {
			payload["warn_days"] = *w.warnDays
		}
		sent, err = j.d.Outbox.EnqueueOnce(ctx, w.id, port.Event{
			Type: lifecycle.EventDeadlineApproaching, TenantID: locked.TenantID, OrderingKey: locked.ID, Subject: locked.ID.String(),
			Payload: payload, Job: securityJob,
		})
		return err
	})
	return sent, err
}

// expire moves one claimed security in its own transaction, which locks the Tender row and then the security (§10.2).
func (j *SecurityDeadlines) expire(ctx context.Context, ref portcomm.SecurityRef) (bool, error) {
	moved := false
	err := j.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		moved = false
		found, err := j.d.Store.GetSecurity(ctx, ref.TenantID, ref.SecurityID)
		if errors.Is(err, commercial.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := j.d.Tenders.Lock(ctx, ref.TenantID, found.TenderID); err != nil {
			return err
		}
		cur, err := j.d.Store.LockSecurity(ctx, ref.TenantID, ref.SecurityID)
		if errors.Is(err, commercial.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !cur.Status.Expirable() {
			return nil
		}
		ok, err := j.d.Deadlines.Expire(ctx, ref.TenantID, ref.SecurityID, j.now().UTC().Format(time.DateOnly))
		if err != nil || !ok {
			return err
		}
		_, err = j.d.Evidence.Append(ctx, evidence.Draft{
			ID: j.newID(), TenantID: ref.TenantID, ChainKey: cur.TenderID, OccurredAt: j.now(), EntryType: commercial.EntrySecurityRecordMoved,
			Actor: evidence.JobActor(securityJob), Payload: commercial.SecurityMovedFacts(cur, cur.Status, commercial.SecurityExpired),
		})
		moved = err == nil
		return err
	})
	if err == nil && moved {
		j.metrics.SecurityExpired()
	}
	return moved, err
}
