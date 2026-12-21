package consumer

import (
	"context"
	"time"

	"github.com/google/uuid"

	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// DepartureHandlers move the tenant's departure record on the membership events TenantStateChanged and
// TenantMembershipsPurged, in the inbox transaction (§19.6, §6.2.1.31).
func DepartureHandlers(s *svclc.DepartureEvents) map[string][]Handler {
	type payload struct {
		Status    string    `json:"status"`
		ChangedAt time.Time `json:"changed_at"`
	}
	read := func(ev Event) (payload, error) {
		in, err := Decode[payload](ev)
		if err != nil || ev.TenantID == uuid.Nil || in.ChangedAt.IsZero() {
			return in, ErrPoison
		}
		return in, nil
	}
	// TenantMembershipsPurged carries the tenant and an optional actor, no time, so the envelope's time orders it. Its
	// envelope id authorises the key destruction, so an id that is no UUID cannot start one (§19.6 step 1).
	purgedAt := func(ev Event) (time.Time, uuid.UUID, error) {
		id, idErr := uuid.Parse(ev.ID)
		if _, err := Decode[struct{}](ev); err != nil || idErr != nil || ev.TenantID == uuid.Nil || ev.Time.IsZero() {
			return time.Time{}, uuid.Nil, ErrPoison
		}
		return ev.Time, id, nil
	}
	return map[string][]Handler{
		"TenantStateChanged": {{Apply: func(ctx context.Context, ev Event, _ any) ([]string, error) {
			in, err := read(ev)
			if err != nil {
				return nil, err
			}
			return nil, s.StateChanged(ctx, ev.TenantID, in.Status, in.ChangedAt)
		}}},
		"TenantMembershipsPurged": {{Apply: func(ctx context.Context, ev Event, _ any) ([]string, error) {
			at, id, err := purgedAt(ev)
			if err != nil {
				return nil, err
			}
			return nil, s.MembershipsPurged(ctx, ev.TenantID, at, id)
		}}},
	}
}
