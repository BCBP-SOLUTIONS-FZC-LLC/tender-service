package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// Generation event types the module handles (§6.2.3.10).
const (
	GenerationProgressed = "GenerationProgressed"
	OutlineReady         = "OutlineReady"
	SectionCompleted     = "SectionCompleted"
	GenerationCompleted  = "GenerationCompleted"
	GenerationFailed     = "GenerationFailed"
	GenerationCancelled  = "GenerationCancelled"
	generationConsumer   = "llm_generation"
	progressTTL          = 2 * time.Hour
)

// ErrRunStarting asks for a redelivery: the event names no run, but its Tender holds a run whose start answer has not
// committed (§6.2.3.10).
var ErrRunStarting = errors.New("authoring: a run of the Tender is starting")

// GenerationEvent is the part of a generation event the handlers read.
type GenerationEvent struct {
	ID             string
	Type           string
	TenantID       uuid.UUID
	At             time.Time
	GenerationID   string
	TenderID       *uuid.UUID
	ProgressSeq    int64
	OutlineVersion int
	SectionRef     string
	State          string
	Reason         string
	Kind           string
}

// PreparedGeneration is what a handler read or called before its transaction.
type PreparedGeneration struct {
	run      authoring.Run
	tenderID uuid.UUID
	release  bool
	gap      *sealedGap
}

func systemIdentity(tenantID uuid.UUID, trace string) identity.Identity {
	return identity.Identity{TenantID: tenantID, System: true, RequestID: trace}
}

// runActor is the actor of an entry that a job or consumer records for a run: its automation principal (§7.3.27).
func runActor(r authoring.Run, job string) evidence.Actor {
	a := evidence.JobActor(job)
	a.SubjectID = r.PrincipalID
	return a
}

// PrepareGeneration finds the event's run and makes the calls the event needs before the transaction: the automatic
// outline release of OutlineReady and the encryption of a SectionCompleted gap. A nil answer skips the event.
func (a *Authoring) PrepareGeneration(ctx context.Context, ev GenerationEvent) (*PreparedGeneration, error) {
	r, err := a.d.Store.RunByGeneration(ctx, ev.TenantID, ev.GenerationID)
	if errors.Is(err, authoring.ErrNotFound) {
		if ev.TenderID != nil {
			if starting, err := a.d.Store.StartingRunOfTender(ctx, ev.TenantID, *ev.TenderID); err != nil || starting {
				return nil, errors.Join(ErrRunStarting, err)
			}
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d, err := a.d.Store.DeliverableByID(ctx, ev.TenantID, r.DeliverableID)
	if err != nil {
		return nil, err
	}
	p := &PreparedGeneration{run: r, tenderID: d.TenderID}
	switch ev.Type {
	case OutlineReady:
		if r.EndedAt != nil || !r.AutoRelease || r.OutlineReleasedAt != nil {
			return nil, nil
		}
		err := a.approveOutline(ctx, ev.TenantID, principalCaller(r), ev.GenerationID, ev.OutlineVersion,
			"outline:"+ev.GenerationID+":"+strconv.Itoa(ev.OutlineVersion))
		if e, ok := errcode.As(err); ok && e.Code == errcode.OutlineVersionStale {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		p.release = true
	case SectionCompleted:
		if ev.State == "gap" {
			g, err := a.sealGap(ctx, ev.TenantID, authoring.GapText{
				Description: "The generation found too little evidence to write the Section.",
			})
			if err != nil {
				return nil, err
			}
			p.gap = &g
		}
	}
	return p, nil
}

// ApplyGeneration records an event in the inbox transaction (§6.2.3.10). A run that has ended is skipped.
func (a *Authoring) ApplyGeneration(ctx context.Context, ev GenerationEvent, p *PreparedGeneration) error {
	if p == nil {
		return nil
	}
	r := p.run
	id := systemIdentity(ev.TenantID, generationConsumer)
	id.UserID = r.PrincipalID
	actor := runActor(r, generationConsumer)
	at := ev.At
	if at.IsZero() {
		at = a.now()
	}
	switch ev.Type {
	case GenerationProgressed:
		a.progressed(ctx, r, ev)
	case OutlineReady:
		if p.release {
			err := a.recordRelease(ctx, actor, ev.ID, p.tenderID, r, ev.OutlineVersion, r.StartedBy, true)
			if e, ok := errcode.As(err); ok && e.Code == errcode.OutlineNotReady {
				return nil
			}
			return err
		}
	case SectionCompleted:
		return a.sectionCompleted(ctx, id, p, ev)
	case GenerationCompleted:
		if ev.Kind == "document" {
			return a.endRun(ctx, actor, ev.ID, p.tenderID, r, at, authoring.EndCompleted, sourceEvent)
		}
	case GenerationFailed:
		return a.endRun(ctx, actor, ev.ID, p.tenderID, r, at, authoring.FailureReason(ev.Reason), sourceEvent)
	case GenerationCancelled:
		return a.endRun(ctx, actor, ev.ID, p.tenderID, r, at, authoring.EndCancelled, sourceEvent)
	}
	return nil
}

// ProgressKey is the advisory cache key of a run's last progress event, read by the reconciliation job.
func ProgressKey(tenantID, runID uuid.UUID) string {
	return "tnd:runprog:" + tenantID.String() + ":" + runID.String()
}

type progress struct {
	Seq int64     `json:"seq"`
	At  time.Time `json:"at"`
}

// progressed stores a newer progress_seq and its time; an older or repeated one is skipped.
func (a *Authoring) progressed(ctx context.Context, r authoring.Run, ev GenerationEvent) {
	if r.EndedAt != nil {
		return
	}
	key := ProgressKey(r.TenantID, r.ID)
	if raw, ok := a.d.Cache.Get(ctx, key); ok {
		var last progress
		if json.Unmarshal(raw, &last) == nil && ev.ProgressSeq <= last.Seq {
			return
		}
	}
	if raw, err := json.Marshal(progress{Seq: ev.ProgressSeq, At: ev.At}); err == nil {
		a.d.Cache.Set(ctx, key, raw, progressTTL)
	}
}

// sectionCompleted raises an insufficient-evidence gap for a Section the run left as a gap, and closes it as
// re-extracted once a later run completes the Section. A failed Section changes nothing.
func (a *Authoring) sectionCompleted(ctx context.Context, id identity.Identity, p *PreparedGeneration, ev GenerationEvent) error {
	sections, err := a.d.Reads.Sections(ctx, id.TenantID, p.run.DeliverableID, 0, 1000)
	if err != nil {
		return err
	}
	var sec *authoring.Section
	for i := range sections {
		if sections[i].EntryKey != nil && *sections[i].EntryKey == ev.SectionRef {
			sec = &sections[i]
		}
	}
	if sec == nil {
		return nil
	}
	switch ev.State {
	case "gap":
		return a.raiseGap(ctx, id, p.tenderID, &p.run.DeliverableID, authoring.NewGap{
			ID: p.gap.id, Source: authoring.GapInsufficientEvidence, SectionID: &sec.ID, Protected: p.gap.protected,
		})
	case "complete":
		open, err := a.d.Store.OpenGapsOfSection(ctx, id.TenantID, sec.ID, authoring.GapInsufficientEvidence)
		if err != nil {
			return err
		}
		for _, g := range open {
			if err := a.closeReExtracted(ctx, id, g); err != nil {
				return err
			}
		}
	}
	return nil
}
