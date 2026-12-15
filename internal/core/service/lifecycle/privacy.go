package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultPrivacyRequest = "privacy_request"

type PrivacyDeps struct {
	Tx       port.Transactor
	Store    portlc.PrivacyStore
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Writes   *write.Runner
}

// Privacy files and reads the erasure and subject access requests (§19.4, §19.5, §5.2.1.13).
type Privacy struct {
	d     PrivacyDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewPrivacy(d PrivacyDeps) *Privacy {
	return &Privacy{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// RequestErasure files an erasure request. A repeated key answers the first request before any check (§10.3 rule 4); the
// subject is checked in the effect transaction, so a refused request leaves no key row (§19.4 step 1, §10.3 rule 5).
func (p *Privacy) RequestErasure(ctx context.Context, id identity.Identity, key *write.Key, in lifecycle.ErasureInput) (lifecycle.PrivacyRequest, bool, error) {
	if !id.IsTenantAdmin() {
		return lifecycle.PrivacyRequest{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	if res, done, err := p.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return lifecycle.PrivacyRequest{}, false, err
		}
		got, err := p.read(ctx, id.TenantID, res.ID)
		return got, true, err
	}
	if err := in.Check(); err != nil {
		return lifecycle.PrivacyRequest{}, false, err
	}
	req := lifecycle.PrivacyRequest{
		ID: p.newID(), TenantID: id.TenantID, Kind: lifecycle.PrivacyKindErasure, SubjectKind: in.SubjectKind, SubjectUserID: in.UserID,
		ContactOwnerKind: in.OwnerKind, ContactOwnerID: in.OwnerID, ContactEntryID: in.EntryID, TenderID: in.TenderID,
		DocumentVersionID: in.DocumentVersionID, LegalDeterminationRef: in.LegalDeterminationRef, Basis: &in.Basis, Reference: in.Reference,
		RequestedBy: id.UserID,
	}
	check := func(ctx context.Context) error { return p.checkSubject(ctx, id.TenantID, in) }
	return p.file(ctx, id, key, req, check, func(ctx context.Context, stored lifecycle.PrivacyRequest) error {
		if err := p.append(ctx, id, lifecycle.EntryErasureRequested, lifecycle.ErasureRequestedFacts(stored, id.AuthTime)); err != nil {
			return err
		}
		return p.d.Outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventErasureRequested, TenantID: id.TenantID, OrderingKey: id.TenantID, Subject: id.TenantID.String(),
			Payload: lifecycle.ErasureRequestedEvent(stored),
		})
	})
}

// RequestSubjectAccess files the export of what the service holds about a person (§19.5 step 1).
func (p *Privacy) RequestSubjectAccess(ctx context.Context, id identity.Identity, key *write.Key, in lifecycle.SubjectAccessInput) (lifecycle.PrivacyRequest, bool, error) {
	if !id.IsTenantAdmin() {
		return lifecycle.PrivacyRequest{}, false, errcode.New(errcode.RoleInsufficient, "")
	}
	if res, done, err := p.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return lifecycle.PrivacyRequest{}, false, err
		}
		got, err := p.read(ctx, id.TenantID, res.ID)
		return got, true, err
	}
	if err := in.Check(); err != nil {
		return lifecycle.PrivacyRequest{}, false, err
	}
	req := lifecycle.PrivacyRequest{
		ID: p.newID(), TenantID: id.TenantID, Kind: lifecycle.PrivacyKindSubjectAccess, SubjectKind: lifecycle.SubjectUser, SubjectUserID: &in.UserID,
		Reference: in.Reference, RequestedBy: id.UserID,
	}
	return p.file(ctx, id, key, req, nil, func(ctx context.Context, stored lifecycle.PrivacyRequest) error {
		return p.append(ctx, id, lifecycle.EntrySubjectAccessRequested, lifecycle.SubjectAccessRequestedFacts(stored, id.AuthTime))
	})
}

// file runs the checks, then writes the request row and runs the entry and event of its kind, in one transaction with
// the key row.
func (p *Privacy) file(ctx context.Context, id identity.Identity, key *write.Key, req lifecycle.PrivacyRequest,
	check func(context.Context) error, effects func(context.Context, lifecycle.PrivacyRequest) error,
) (lifecycle.PrivacyRequest, bool, error) {
	res, replayed, err := p.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		if check != nil {
			if err := check(ctx); err != nil {
				return idempotency.Result{}, err
			}
		}
		stored, err := p.d.Store.InsertPrivacyRequest(ctx, req)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := effects(ctx, stored); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 202, Type: resultPrivacyRequest, ID: stored.ID}, nil
	})
	if err != nil {
		return lifecycle.PrivacyRequest{}, false, err
	}
	got, err := p.read(ctx, id.TenantID, res.ID)
	return got, replayed, err
}

// checkSubject refuses a subject the tenant does not hold and a document version a record cites (§19.4 steps 1 and 6).
// A handover sender is answered as unknown until handovers are built.
func (p *Privacy) checkSubject(ctx context.Context, tenantID uuid.UUID, in lifecycle.ErasureInput) error {
	unknown := errcode.New(errcode.ErasureSubjectUnknown, "")
	switch in.SubjectKind {
	case lifecycle.SubjectUser:
		known, err := p.d.Store.UserKnown(ctx, tenantID, *in.UserID)
		if err != nil {
			return err
		}
		if !known {
			return unknown
		}
	case lifecycle.SubjectContact:
		if *in.OwnerKind != lifecycle.OwnerTenderPartner {
			return unknown
		}
		exists, err := p.d.Store.TenderExists(ctx, tenantID, *in.OwnerID)
		if err != nil {
			return err
		}
		if !exists {
			return unknown
		}
	case lifecycle.SubjectDocumentVersion:
		cited, found, err := p.d.Store.VersionCited(ctx, tenantID, *in.TenderID, *in.DocumentVersionID)
		switch {
		case err != nil:
			return err
		case !found:
			return unknown
		case cited:
			return errcode.New(errcode.ErasureRefusedCited, "")
		}
	}
	return nil
}

func (p *Privacy) append(ctx context.Context, id identity.Identity, entry string, facts map[string]any) error {
	_, err := p.d.Evidence.Append(ctx, evidence.Draft{
		ID: p.newID(), TenantID: id.TenantID, ChainKey: id.TenantID, OccurredAt: p.now().UTC(), EntryType: entry,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	return err
}

func (p *Privacy) read(ctx context.Context, tenantID, requestID uuid.UUID) (lifecycle.PrivacyRequest, error) {
	var out lifecycle.PrivacyRequest
	err := p.d.Tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		out, err = p.d.Store.PrivacyRequest(ctx, tenantID, requestID)
		return err
	})
	if errors.Is(err, lifecycle.ErrNotFound) {
		return out, errcode.New(errcode.PrivacyRequestNotFound, "")
	}
	return out, err
}

// Get reads the state of a request of the kind (§5.2.1.13.2, §5.2.1.13.4). A request of the other kind is not found.
func (p *Privacy) Get(ctx context.Context, id identity.Identity, kind string, requestID uuid.UUID) (lifecycle.PrivacyRequest, error) {
	if !id.IsTenantAdmin() {
		return lifecycle.PrivacyRequest{}, errcode.New(errcode.RoleInsufficient, "")
	}
	r, err := p.read(ctx, id.TenantID, requestID)
	if err == nil && r.Kind != kind {
		return lifecycle.PrivacyRequest{}, errcode.New(errcode.PrivacyRequestNotFound, "")
	}
	return r, err
}
