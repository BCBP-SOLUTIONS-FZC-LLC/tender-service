package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// DepartureEvents moves a tenant's departure record on the membership events TenantStateChanged and
// TenantMembershipsPurged (§19.6 states, §6.2.1.31). Both run in the inbox transaction, so the move, its evidence entry and
// the event's claim commit together.
type DepartureEvents struct {
	store    portlc.DepartureStore
	evidence port.EvidenceLog
}

func NewDepartureEvents(store portlc.DepartureStore, ev port.EvidenceLog) *DepartureEvents {
	return &DepartureEvents{store: store, evidence: ev}
}

// noRecord names the state a tenant that never had a departure window moves from in the evidence entry.
const noRecord = "none"

// StateChanged applies a TenantStateChanged. An event not newer than the last move is stale and moves nothing (§19.6 rule 2).
func (d *DepartureEvents) StateChanged(ctx context.Context, tenantID uuid.UUID, status string, changedAt time.Time) error {
	row, err := d.current(ctx, tenantID)
	if err != nil {
		return err
	}
	if last := row.LastStateChangedAt; last != nil && !changedAt.After(*last) {
		return nil
	}
	times := portlc.DepartureTimes{ChangedAt: &changedAt}
	to, cause, moves := lifecycle.NextState(row.State, status)
	if !moves {
		if row.State == "" {
			// A tenant that is not leaving keeps the time on a closed row, so an older cancellation that arrives late is stale.
			if err := d.insert(ctx, tenantID, lifecycle.DepartureClosed, times); err != nil {
				return err
			}
		}
		return d.store.NoteStateChange(ctx, tenantID, changedAt)
	}
	if to == lifecycle.DepartureWindowOpen {
		times.WindowOpenedAt = &changedAt
	}
	return d.move(ctx, tenantID, row, to, cause, times)
}

// MembershipsPurged starts the destruction of a tenant whose memberships the Organization Service has purged (§19.6).
// eventID is the envelope id, kept as the authorising event of the key destruction (§19.6 step 1).
func (d *DepartureEvents) MembershipsPurged(ctx context.Context, tenantID uuid.UUID, changedAt time.Time, eventID uuid.UUID) error {
	row, err := d.current(ctx, tenantID)
	if err != nil {
		return err
	}
	to, moves := lifecycle.StateAfterPurge(row.State)
	if !moves {
		return nil
	}
	return d.move(ctx, tenantID, row, to, lifecycle.CauseMembershipsPurge,
		portlc.DepartureTimes{ChangedAt: &changedAt, DestructionStartedAt: &changedAt, PurgedEventID: &eventID})
}

// current reads the record under a row lock, so a concurrent event waits and then reads the state this one leaves; a tenant
// with no record has the empty state.
func (d *DepartureEvents) current(ctx context.Context, tenantID uuid.UUID) (lifecycle.Departure, error) {
	row, err := d.store.LockDeparture(ctx, tenantID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return lifecycle.Departure{}, nil
	}
	return row, err
}

// errDepartureMoved is a move whose row another transaction changed after it was read. The event fails and is delivered
// again, so it is judged against the row as it now is.
var errDepartureMoved = errors.New("departure moved by another transaction")

// insert adds the tenant's first row. The insert keeps a row that a concurrent event added first, so the row is read back.
func (d *DepartureEvents) insert(ctx context.Context, tenantID uuid.UUID, state string, times portlc.DepartureTimes) error {
	if err := d.store.InsertDeparture(ctx, tenantID, state, times); err != nil {
		return err
	}
	row, err := d.store.LockDeparture(ctx, tenantID)
	if err != nil {
		return err
	}
	if row.State != state {
		return errDepartureMoved
	}
	return nil
}

func (d *DepartureEvents) move(ctx context.Context, tenantID uuid.UUID, row lifecycle.Departure, to, cause string, times portlc.DepartureTimes) error {
	from := row.State
	if from == "" {
		if err := d.insert(ctx, tenantID, to, times); err != nil {
			return err
		}
	} else {
		moved, err := d.store.MoveDeparture(ctx, tenantID, from, to, times)
		if err != nil {
			return err
		}
		if !moved {
			return errDepartureMoved
		}
	}
	if from == "" || from == lifecycle.DepartureClosed && row.WindowOpenedAt == nil {
		from = noRecord
	}
	_, err := d.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: tenantID, ChainKey: tenantID, OccurredAt: *times.ChangedAt,
		EntryType: lifecycle.EntryTenantDepartureMoved, Actor: evidence.JobActor("membership-consumer"),
		Payload: lifecycle.DepartureMovedFacts(from, to, cause),
	})
	return err
}
