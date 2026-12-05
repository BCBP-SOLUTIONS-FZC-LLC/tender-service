package lifecycle

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	// ResultAccessGrant and ResultAccessRevoke are the result types of the grant and revoke rows the approval
	// reconciler's sweep repairs (§8.6).
	ResultAccessGrant  = resultGrant
	ResultAccessRevoke = resultRevoke

	// pendingTable binds the encrypted request to the idempotency row kind.
	pendingTable = "idempotency_key"

	kindGrant  = "grant"
	kindRevoke = "revoke"
	// kindRetained is a grant kept at a restriction (§7.1.27).
	kindRetained = "retained"
)

var _ port.StaleRepair = (*Grants)(nil)

// actorRef is the caller of a grant request as the repair needs the caller: the id and the headers the engine reads.
type actorRef struct {
	UserID      uuid.UUID         `json:"user_id"`
	Roles       []string          `json:"roles,omitempty"`
	Departments map[string]string `json:"departments,omitempty"`
}

func newActor(id identity.Identity) actorRef {
	a := actorRef{UserID: id.UserID, Roles: id.Roles, Departments: map[string]string{}}
	for dept, level := range id.Departments {
		a.Departments[dept.String()] = level.String()
	}
	return a
}

func (a actorRef) identity(tenantID uuid.UUID) identity.Identity {
	id := identity.Identity{TenantID: tenantID, UserID: a.UserID, Roles: a.Roles, Departments: map[uuid.UUID]identity.Level{}}
	for dept, level := range a.Departments {
		if d, err := uuid.Parse(dept); err == nil {
			id.Departments[d] = identity.ParseLevel(level)
		}
	}
	return id
}

// grantRequest is what the repair of a stale grant or revoke row needs: the Tender, the person and level, and the
// caller whose act it was (§8.6).
type grantRequest struct {
	Kind      string     `json:"kind"`
	TenderID  uuid.UUID  `json:"tender_id"`
	UserID    uuid.UUID  `json:"user_id"`
	Level     string     `json:"level,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Actor     actorRef   `json:"actor"`
}

// sealRequest encrypts the request before the claim transaction, because encryption calls the key service.
func (s *Grants) sealRequest(ctx context.Context, id identity.Identity, r grantRequest) (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return s.crypto.Encrypt(ctx, id.TenantID, pendingTable, r.UserID, raw)
}

func (s *Grants) openRequest(ctx context.Context, tenantID uuid.UUID, row port.StaleRow, ciphertext string) (grantRequest, error) {
	plain, err := s.crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: pendingTable, RowID: row.ResultID, Ciphertext: ciphertext}})
	if err != nil {
		return grantRequest{}, err
	}
	var r grantRequest
	return r, json.Unmarshal(plain[0], &r)
}

// RepairStale finishes the second transaction of a grant or a revoke whose request stopped after its peer call, or
// releases the row when the peer shows no effect (§8.6, §7.4.14 step 8).
func (s *Grants) RepairStale(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	rec, err := s.writes.Pending(ctx, row.TenantID, row.Key)
	if err != nil || rec == nil || rec.Result != nil || rec.Pending == "" {
		return port.StaleLeft, err
	}
	req, err := s.openRequest(ctx, row.TenantID, row, rec.Pending)
	if err != nil {
		return port.StaleLeft, err
	}
	switch row.ResultType {
	case resultGrant:
		return s.repairGrant(ctx, row, rec, req)
	case resultRevoke:
		return s.repairRevoke(ctx, row, rec, req)
	default:
		return port.StaleLeft, nil
	}
}

func (s *Grants) release(ctx context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	if err := s.writes.Release(ctx, row.TenantID, row.Key); err != nil {
		return port.StaleLeft, err
	}
	return port.StaleReleased, nil
}

// repairGrant runs the second transaction of a grant the Tender ACL Service holds at the requested level, and releases
// the row of one it does not hold (§7.1.29).
func (s *Grants) repairGrant(ctx context.Context, row port.StaleRow, rec *idempotency.Record, req grantRequest) (port.StaleOutcome, error) {
	held, err := s.find(ctx, req.Actor.identity(row.TenantID), req.TenderID, req.UserID)
	switch {
	case notFoundGrant(err), err == nil && held.Level != access.ParseLevel(req.Level):
		if req.Kind == kindRetained {
			return s.repairRetainedAbsent(ctx, row, rec, req)
		}
		return s.release(ctx, row)
	case err != nil:
		return port.StaleLeft, err
	}
	actor := req.Actor.identity(row.TenantID)
	done, err := s.writes.Repair(ctx, row.TenantID, row.Key, rec.Fingerprint, func(ctx context.Context) (*idempotency.Result, error) {
		if err := lockTender(ctx, s.store, row.TenantID, req.TenderID); err != nil {
			return nil, err
		}
		if err := s.enqueueGranted(ctx, actor, req.TenderID, held); err != nil {
			return nil, err
		}
		return &idempotency.Result{Status: 201, Type: resultGrant, ID: req.UserID}, nil
	})
	if err != nil || !done {
		return port.StaleLeft, err
	}
	s.cache.Delete(ctx, DashboardKey(row.TenantID, req.UserID))
	return port.StaleRepaired, nil
}

// repairRetainedAbsent deletes the row of a retained grant the Tender ACL Service does not hold and tells its holder to
// ask for access, as a restriction does for a holder it keeps no grant for (§7.1.27).
func (s *Grants) repairRetainedAbsent(ctx context.Context, row port.StaleRow, rec *idempotency.Record, req grantRequest) (port.StaleOutcome, error) {
	actor := req.Actor.identity(row.TenantID)
	steps, err := s.engine.OpenSteps(ctx, actor, nil, &req.UserID)
	if err != nil {
		return port.StaleLeft, err
	}
	done, err := s.writes.Repair(ctx, row.TenantID, row.Key, rec.Fingerprint, func(ctx context.Context) (*idempotency.Result, error) {
		if err := lockTender(ctx, s.store, row.TenantID, req.TenderID); err != nil {
			return nil, err
		}
		events, err := grantRequiredEvents(ctx, s.store, row.TenantID, req.TenderID, steps, map[uuid.UUID]bool{req.UserID: true}, "restricted_without_grant")
		if err != nil {
			return nil, err
		}
		return nil, s.outbox.Enqueue(ctx, events...)
	})
	if err != nil || !done {
		return port.StaleLeft, err
	}
	s.cache.Delete(ctx, DashboardKey(row.TenantID, req.UserID))
	return port.StaleReleased, nil
}

// repairRevoke runs the second transaction of a revoke whose grant is gone from the Tender ACL Service, and releases the
// row of one still held. The holder's open steps are read now, as the request read them before its call (§7.1.29).
func (s *Grants) repairRevoke(ctx context.Context, row port.StaleRow, rec *idempotency.Record, req grantRequest) (port.StaleOutcome, error) {
	_, err := s.find(ctx, req.Actor.identity(row.TenantID), req.TenderID, req.UserID)
	switch {
	case err == nil:
		return s.release(ctx, row)
	case !notFoundGrant(err):
		return port.StaleLeft, err
	}
	actor := req.Actor.identity(row.TenantID)
	steps, err := s.engine.OpenSteps(ctx, actor, nil, &req.UserID)
	if err != nil {
		return port.StaleLeft, err
	}
	done, err := s.writes.Repair(ctx, row.TenantID, row.Key, rec.Fingerprint, func(ctx context.Context) (*idempotency.Result, error) {
		res, err := s.revoked(ctx, actor, req.TenderID, req.UserID, steps)
		return &res, err
	})
	if err != nil || !done {
		return port.StaleLeft, err
	}
	setSecurityEpoch(ctx, s.cache, s.now(), row.TenantID, req.TenderID)
	s.cache.Delete(ctx, DashboardKey(row.TenantID, req.UserID))
	return port.StaleRepaired, nil
}

func requestOf(kind string, tenderID uuid.UUID, id identity.Identity, g lifecycle.AccessGrant) grantRequest {
	return grantRequest{Kind: kind, TenderID: tenderID, UserID: g.UserID, Level: g.Level.String(), ExpiresAt: g.ExpiresAt, Actor: newActor(id)}
}
