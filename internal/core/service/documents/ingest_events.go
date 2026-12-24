package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const ingestConsumer = "llm_document"

// IngestEvents applies ingestion's events to the document versions (§6.2.2.13, §7.2.12). Each method runs in
// the inbox transaction. An event for a missing or purged version, or a move the table refuses, changes
// nothing and returns no error, because a redelivery cannot make it apply.
type IngestEvents struct {
	hooks      portdoc.AuthoringHooks
	triggers   portlc.StageTriggers
	tx         port.Transactor
	tenders    portlc.TenderAccess
	store      portdoc.IngestStore
	grants     portlc.SystemGrantList
	evidence   port.EvidenceLog
	outbox     port.Outbox
	extraction portlc.ExtractionTrigger
	metrics    port.Metrics
	log        port.Logger
	now        func() time.Time
}

func NewIngestEvents(tx port.Transactor, tenders portlc.TenderAccess, store portdoc.IngestStore, grants portlc.SystemGrantList,
	log port.EvidenceLog, out port.Outbox, extraction portlc.ExtractionTrigger, m port.Metrics, logger port.Logger,
) *IngestEvents {
	return &IngestEvents{tx: tx, tenders: tenders, store: store, grants: grants, evidence: log, outbox: out, extraction: extraction,
		metrics: m, log: logger, now: time.Now}
}

// WithAuthoring names the Authoring module's required-document check, run when a proposal changes a role (§7.2.20).
func (s *IngestEvents) WithAuthoring(h portdoc.AuthoringHooks) *IngestEvents {
	s.hooks = h
	return s
}

// WithStageTriggers names the stage trigger check, run after a proposal's transaction commits (§7.1.34).
func (s *IngestEvents) WithStageTriggers(t portlc.StageTriggers) *IngestEvents {
	s.triggers = t
	return s
}

// grantPage is the page size of the grant list read for a restricted Tender's audience.
const grantPage = 500

// Audience lists the users who hold a grant of at least view level on the restricted Tender of a version, for the
// events that name recipients. It reads the Tender and the grant list before the inbox transaction, because the list
// is a peer call (§7.2.12 step 5, §6.2.2.7). A version of an ordinary Tender, or of none, has no audience here.
func (s *IngestEvents) Audience(ctx context.Context, tenantID, versionID uuid.UUID) ([]uuid.UUID, error) {
	var t lifecycle.Tender
	found := false
	if err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		v, err := s.store.Get(ctx, tenantID, versionID)
		if errors.Is(err, documents.ErrNotFound) || (err == nil && v.TenderID == nil) {
			return nil
		}
		if err != nil {
			return err
		}
		t, err = s.tenders.Lock(ctx, tenantID, *v.TenderID)
		found = err == nil
		return err
	}); err != nil || !found || !t.Restricted {
		return nil, err
	}
	var users []uuid.UUID
	now := s.now()
	for offset := 0; ; offset += grantPage {
		page, more, err := s.grants.SystemGrants(ctx, tenantID, t.ID, grantPage, offset)
		if err != nil {
			return nil, err
		}
		for _, g := range page {
			if (access.Grant{Level: g.Level, ExpiresAt: g.ExpiresAt}).Allows(access.LevelView, now) {
				users = append(users, g.UserID)
			}
		}
		if !more {
			return users, nil
		}
	}
}

// Received stores ingestion's collection on the Tender once (§7.2.12 step 2).
func (s *IngestEvents) Received(ctx context.Context, tenantID, versionID, collectionID uuid.UUID) error {
	v, ok, err := s.version(ctx, tenantID, versionID, "DocumentReceived")
	if err != nil || !ok || v.TenderID == nil {
		return err
	}
	return s.tenders.SetCollection(ctx, tenantID, *v.TenderID, collectionID)
}

// PrepareProposed reads the Domain Profile and seals the gap descriptions of the required-document check that a
// proposal changing the version's role runs, before the inbox transaction (§7.2.20 step 2). A proposal that leaves the
// role as it is, a role a person set, and a version with no Tender need nothing.
func (s *IngestEvents) PrepareProposed(ctx context.Context, tenantID, versionID uuid.UUID, role string) (profile.RequiredDocumentsInput, error) {
	if s.hooks == nil {
		return profile.RequiredDocumentsInput{}, nil
	}
	var regime *string
	if err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		v, err := s.store.Get(ctx, tenantID, versionID)
		if errors.Is(err, documents.ErrNotFound) || (err == nil && (v.TenderID == nil || v.RoleSource == documents.RolePerson || v.Role == role)) {
			return nil
		}
		if err != nil {
			return err
		}
		t, err := s.tenders.Lock(ctx, tenantID, *v.TenderID)
		regime = t.Regime
		return err
	}); err != nil || regime == nil {
		return profile.RequiredDocumentsInput{}, err
	}
	return s.hooks.PrepareRequiredDocuments(ctx, tenantID, regime)
}

// Proposed reconciles a proposed role; a role a person set stays (§7.2.10 steps 5 and 6). The required-document check
// takes the input PrepareProposed read.
func (s *IngestEvents) Proposed(ctx context.Context, tenantID, versionID uuid.UUID, role string, confidence float64, required profile.RequiredDocumentsInput) error {
	v, ok, err := s.version(ctx, tenantID, versionID, "DocumentClassificationProposed")
	if err != nil || !ok || v.RoleSource == documents.RolePerson || v.TenderID == nil {
		return err
	}
	t, err := s.tenders.Lock(ctx, tenantID, *v.TenderID)
	if err != nil {
		return err
	}
	out, err := s.store.SetRoleByProposal(ctx, tenantID, versionID, role, confidence)
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if v.IngestState == documents.IngestReceived {
		if _, _, _, err := s.move(ctx, tenantID, versionID, "DocumentClassificationProposed", portdoc.IngestMove{To: documents.IngestClassified}); err != nil {
			return err
		}
	}
	if out.Role == v.Role {
		return nil
	}
	if err := s.append(ctx, out, documents.EntryRoleChanged, map[string]any{
		"document_version_id": out.ID, "document_id": out.DocumentID, "document_role": out.Role,
		"role_source": string(out.RoleSource), "role_version": out.RoleVersion,
	}); err != nil {
		return err
	}
	if err := s.outbox.Enqueue(ctx, port.Event{
		Type: documents.EventDocumentClassified, TenantID: tenantID, OrderingKey: t.ID, Subject: t.ID.String(),
		Payload: map[string]any{
			"tender_id": t.ID, "document_id": out.DocumentID, "document_version_id": out.ID, "document_role": out.Role,
			"role_source": string(out.RoleSource), "role_confidence": out.RoleConfidence, "role_version": out.RoleVersion,
		},
	}); err != nil || s.hooks == nil {
		return err
	}
	return s.hooks.CheckRequiredDocuments(ctx, identity.Identity{TenantID: tenantID, System: true, RequestID: ingestConsumer}, t.ID, required)
}

// AfterProposed runs the stage trigger check for the role the version holds, once the proposal's transaction has
// committed. A missing or purged version, or one with no Tender, is left alone (§7.2.10 step 5, §7.1.34).
func (s *IngestEvents) AfterProposed(ctx context.Context, tenantID, versionID uuid.UUID) error {
	if s.triggers == nil {
		return nil
	}
	var v documents.Version
	err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		v, err = s.store.Get(ctx, tenantID, versionID)
		return err
	})
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err != nil || v.TenderID == nil || v.PurgedAt != nil {
		return err
	}
	s.triggers.DocumentRole(ctx, tenantID, *v.TenderID, v.ID, v.Role)
	return nil
}

// Indexed moves the version to Indexed, records the role number ingestion indexed, and asks for an extraction
// on a live Tender (§7.2.12 step 3). The echo of a re-index on a version that is already Indexed moves no state
// and writes no entry; it changes only the role number.
func (s *IngestEvents) Indexed(ctx context.Context, tenantID, versionID uuid.UUID, roleVersion int, allowExtraction bool, audience []uuid.UUID) error {
	v, ok, err := s.version(ctx, tenantID, versionID, "DocumentIndexed")
	if err != nil || !ok || v.TenderID == nil {
		return err
	}
	t, err := s.tenders.Lock(ctx, tenantID, *v.TenderID)
	if err != nil {
		return err
	}
	// Read again: another writer can have moved the version while the lock was waited for.
	if v, ok, err = s.version(ctx, tenantID, versionID, "DocumentIndexed"); err != nil || !ok {
		return err
	}
	if v.IngestState != documents.IngestIndexed {
		if t, v, ok, err = s.applyMove(ctx, t, v, "DocumentIndexed", portdoc.IngestMove{To: documents.IngestIndexed}); err != nil || !ok {
			return err
		}
	}
	if roleVersion > 0 {
		if err := s.store.RaiseRoleReindexed(ctx, tenantID, versionID, roleVersion); err != nil {
			return err
		}
	}
	if err := s.announce(ctx, t, audience, documents.EventDocumentIndexed, map[string]any{
		"tender_id": t.ID, "document_id": v.DocumentID, "document_version_id": v.ID,
	}); err != nil {
		return err
	}
	if !allowExtraction || t.State.Closed() || s.extraction == nil {
		return nil
	}
	return s.extraction.Ask(ctx, tenantID, t.ID)
}

// Quarantined moves the version to Quarantined with the reason, the stage and the failure count (§7.2.12 step 4).
func (s *IngestEvents) Quarantined(ctx context.Context, tenantID, versionID uuid.UUID, reason, stage *string, failures int, audience []uuid.UUID) error {
	t, v, ok, err := s.move(ctx, tenantID, versionID, "DocumentQuarantined", portdoc.IngestMove{
		To: documents.IngestQuarantined, Reason: reason, Stage: stage, Failures: &failures,
	})
	if err != nil || !ok {
		return err
	}
	payload := map[string]any{
		"tender_id": t.ID, "document_id": v.DocumentID, "document_version_id": v.ID, "failure_count": v.IngestFailures,
	}
	if reason != nil {
		payload["reason"] = *reason
	}
	if stage != nil {
		payload["stage"] = *stage
	}
	return s.announce(ctx, t, audience, documents.EventDocumentQuarantined, payload)
}

// Purged records that ingestion removed a purged version's derived data; no row changes (§6.2.2.13).
func (s *IngestEvents) Purged(_ context.Context, tenantID, versionID uuid.UUID) {
	s.log.Info("ingestion purge acknowledged", map[string]any{
		"consumer": ingestConsumer, "tenant_id": tenantID.String(), "document_version_id": versionID.String(),
	})
}

// AllowExtraction is read before the transaction, for the extraction an indexed version asks for.
func (s *IngestEvents) AllowExtraction(ctx context.Context, tenantID uuid.UUID) bool {
	return s.extraction != nil && s.extraction.Allowed(ctx, tenantID)
}

// move locks the Tender, checks the move against document_ingest, applies it and appends DocumentIngestMoved.
func (s *IngestEvents) move(ctx context.Context, tenantID, versionID uuid.UUID, eventType string, m portdoc.IngestMove,
) (lifecycle.Tender, documents.Version, bool, error) {
	v, ok, err := s.version(ctx, tenantID, versionID, eventType)
	if err != nil || !ok || v.TenderID == nil {
		return lifecycle.Tender{}, v, false, err
	}
	t, err := s.tenders.Lock(ctx, tenantID, *v.TenderID)
	if err != nil {
		return t, v, false, err
	}
	// Read again, as in Indexed: applyMove moves from the state the version has under the lock.
	if v, ok, err = s.version(ctx, tenantID, versionID, eventType); err != nil || !ok {
		return t, v, false, err
	}
	return s.applyMove(ctx, t, v, eventType, m)
}

// applyMove checks the move of a locked Tender's version against document_ingest, applies it and appends DocumentIngestMoved.
func (s *IngestEvents) applyMove(ctx context.Context, t lifecycle.Tender, v documents.Version, eventType string, m portdoc.IngestMove,
) (lifecycle.Tender, documents.Version, bool, error) {
	tenantID, versionID := v.TenantID, v.ID
	// No ingestion event moves a version the scan blocked out of Quarantined (§7.2.22 step 11).
	if v.ScanState.Blocked() {
		return t, v, false, nil
	}
	m.From = v.IngestState
	allowed, err := s.store.IngestMoveAllowed(ctx, m.From, m.To)
	if err != nil {
		return t, v, false, err
	}
	if !allowed {
		s.log.Warn("ingestion move refused by the move table", map[string]any{
			"event_type": eventType, "document_version_id": versionID.String(), "from": string(m.From), "to": string(m.To),
		})
		return t, v, false, nil
	}
	out, err := s.store.MoveIngest(ctx, tenantID, versionID, m)
	if errors.Is(err, documents.ErrNotFound) {
		return t, v, false, nil
	}
	if err != nil {
		return t, v, false, err
	}
	err = s.append(ctx, out, documents.EntryIngestMoved, map[string]any{
		"document_version_id": out.ID, "from_state": string(m.From), "to_state": string(out.IngestState),
	})
	return t, out, err == nil, err
}

// version reads the version an event names. A missing version is counted and ignored; a purged one is ignored.
func (s *IngestEvents) version(ctx context.Context, tenantID, versionID uuid.UUID, eventType string) (documents.Version, bool, error) {
	v, err := s.store.Get(ctx, tenantID, versionID)
	if errors.Is(err, documents.ErrNotFound) {
		s.metrics.InboundUnmatched(eventType)
		s.log.Warn("ingestion event for an unknown version", map[string]any{"event_type": eventType, "document_version_id": versionID.String()})
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	return v, v.PurgedAt == nil, nil
}

// announce enqueues an event for the people who may see the Tender: the business-development owner and the working and
// shared departments of an ordinary Tender, and on a restricted Tender only the audience read before the transaction. A Tender
// restricted since that read has an empty audience, so it names no one (§6.2.2.7, §6.2.2.8).
func (s *IngestEvents) announce(ctx context.Context, t lifecycle.Tender, audience []uuid.UUID, eventType string, payload map[string]any) error {
	recipients := []map[string]any{}
	if t.Restricted {
		for _, u := range audience {
			recipients = append(recipients, map[string]any{"kind": "user", "id": u})
		}
	} else {
		working, err := s.tenders.WorkingDepartments(ctx, t.TenantID, t.ID)
		if err != nil {
			return err
		}
		for _, d := range lifecycle.Departments(working, t.SharedDepartmentIDs) {
			recipients = append(recipients, map[string]any{"kind": "department", "id": d.ID})
		}
		if t.BDOwnerUserID != nil {
			recipients = append(recipients, map[string]any{"kind": "user", "id": *t.BDOwnerUserID})
		}
	}
	payload["recipients"] = recipients
	return s.outbox.Enqueue(ctx, port.Event{Type: eventType, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: payload})
}

func (s *IngestEvents) append(ctx context.Context, v documents.Version, entry string, facts map[string]any) error {
	_, err := s.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: v.TenantID, ChainKey: *v.TenderID, OccurredAt: s.now(), EntryType: entry,
		Actor: evidence.JobActor(ingestConsumer), Payload: facts,
	})
	return err
}
