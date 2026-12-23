package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

type hookOf struct {
	calls *[]string
	err   error
}

func (h hookOf) OnTenderRestricted(_ context.Context, _, tenderID uuid.UUID, seq int64) error {
	*h.calls = append(*h.calls, fmt.Sprintf("%s@%d", tenderID, seq))
	return h.err
}

type replayRig struct {
	*restoreRig
	audit  *lifecyclemocks.MockAuditLog
	rs     *lifecyclemocks.MockRestoreReplayStore
	outbox *mocks.MockOutbox
	drafts []evidence.Draft
	events []port.Event
	hooked []string
}

func newReplayRig(t *testing.T) *replayRig {
	t.Helper()
	r := &replayRig{restoreRig: newRestoreRig(t, 5)}
	ctrl := gomock.NewController(t)
	r.audit, r.rs, r.outbox = lifecyclemocks.NewMockAuditLog(ctrl), lifecyclemocks.NewMockRestoreReplayStore(ctrl), mocks.NewMockOutbox(ctrl)
	r.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.drafts = append(r.drafts, d)
		return evidence.Entry{Draft: d, Seq: int64(len(r.drafts))}, nil
	}).AnyTimes()
	r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		r.events = append(r.events, ev...)
		return nil
	}).AnyTimes()
	r.job.WithAuditLog(r.audit, r.rs, r.outbox, hookOf{calls: &r.hooked, err: nil})
	return r
}

var auditTypes = []string{"tender.restricted", "tender.erasure.requested", "tender.erasure.applied",
	"tender.tenant_key.destruction_authorized", "tender.tenant_key.destroyed"}

// entries expects the read of the tenant's four entry types from five minutes before the restore point.
func (r *replayRig) entries(es ...portlc.AuditEntry) {
	r.audit.EXPECT().TenantEntries(gomock.Any(), r.tenant, r.point.Add(-5*time.Minute), auditTypes).Return(es, nil)
}

func (r *replayRig) run(t *testing.T) (RestoreReport, error) {
	t.Helper()
	rep := RestoreReport{TenantID: r.tenant}
	err := r.job.replayAudit(context.Background(), &rep, r.point)
	return rep, err
}

func auditEntry(id, entryType string, payload any) portlc.AuditEntry {
	raw, _ := json.Marshal(payload)
	return portlc.AuditEntry{ID: id, EntryType: entryType, Metadata: raw, OccurredAt: time.Date(2026, 12, 3, 8, 1, 0, 0, time.UTC)}
}

func restrictedEntry(id string, tender uuid.UUID) portlc.AuditEntry {
	return auditEntry(id, "tender.restricted", map[string]any{"tender_id": tender, "chain_seq": 4})
}

func userRequest(tenant uuid.UUID) lifecycle.PrivacyRequest {
	subject := uuid.New()
	return lifecycle.PrivacyRequest{ID: uuid.New(), TenantID: tenant, Kind: lifecycle.PrivacyKindErasure, State: lifecycle.PrivacyPending,
		SubjectKind: lifecycle.SubjectUser, SubjectUserID: &subject, Basis: ptrOf(lifecycle.BasisDataSubject), Reference: "TICKET-77",
		RequestedBy: uuid.New()}
}

func versionRequest(tenant, tender, version uuid.UUID) lifecycle.PrivacyRequest {
	r := userRequest(tenant)
	r.SubjectKind, r.SubjectUserID = lifecycle.SubjectDocumentVersion, nil
	r.TenderID, r.DocumentVersionID, r.LegalDeterminationRef = &tender, &version, ptrOf("LEGAL-5")
	return r
}

func requestedEntry(id string, r lifecycle.PrivacyRequest) portlc.AuditEntry {
	return auditEntry(id, "tender.erasure.requested", lifecycle.ErasureRequestedEvent(r))
}

func appliedEntry(id string, requestID uuid.UUID) portlc.AuditEntry {
	return auditEntry(id, "tender.erasure.applied", map[string]any{"request_id": requestID, "subject_kind": "user", "counts": map[string]int{"comment": 1}})
}

func ptrOf[T any](v T) *T { return &v }

func TestReplayRestrictsAFreeTenderAsTheAPIDoes(t *testing.T) {
	r := newReplayRig(t)
	tender, deptA, deptB, work := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	// the same Tender twice, and the restriction of another that is gone
	gone := uuid.New()
	r.entries(restrictedEntry("e1", tender), restrictedEntry("e2", tender), restrictedEntry("e3", gone))
	before := lifecycle.Tender{ID: tender, TenantID: r.tenant, SharedDepartmentIDs: []uuid.UUID{deptA, deptB}}
	after := lifecycle.Tender{ID: tender, TenantID: r.tenant, Restricted: true, DepartmentsVersion: 9}
	r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(before, nil)
	r.rs.EXPECT().Restrict(gomock.Any(), r.tenant, tender).Return(after, true, nil)
	r.rs.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, tender).Return([]uuid.UUID{work}, nil)
	r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, gone).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)

	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, 1, rep.RestrictionsReplayed)
	assert.Equal(t, 1, rep.RestrictionsNotReplayed)
	assert.Equal(t, []ReplayFinding{{ID: gone.String(), Reason: "the Tender does not exist"}}, rep.RestrictionsListed)

	require.Len(t, r.drafts, 3, "RestrictionApplied, then one DepartmentsUnshared for each shared department")
	assert.Equal(t, lifecycle.EntryRestricted, r.drafts[0].EntryType)
	assert.Equal(t, map[string]any{"tender_id": tender, "departments_version": int64(9), "retained_count": 0}, r.drafts[0].Payload)
	assert.Equal(t, lifecycle.EntryUnshared, r.drafts[1].EntryType)
	assert.Equal(t, deptA, r.drafts[1].Payload["department_id"])
	assert.Equal(t, deptB, r.drafts[2].Payload["department_id"])
	for _, d := range r.drafts {
		assert.Equal(t, tender, d.ChainKey)
		assert.Equal(t, r.tenant, d.TenantID)
		assert.Equal(t, evidence.JobActor("restore_reconciliation"), d.Actor)
	}
	assert.Equal(t, []string{fmt.Sprintf("%s@1", tender)}, r.hooked, "the outcome hook runs with the sequence of the restriction's entry")

	require.Len(t, r.events, 2)
	assert.Equal(t, lifecycle.EventRestricted, r.events[0].Type)
	assert.Equal(t, map[string]any{"tender_id": tender, "chain_seq": int64(1)}, r.events[0].Payload)
	assert.Equal(t, lifecycle.EventDepartmentsChanged, r.events[1].Type)
	for _, e := range r.events {
		assert.Equal(t, tender, e.OrderingKey)
		assert.Equal(t, r.tenant, e.TenantID)
		assert.Equal(t, "restore_reconciliation", e.Job)
	}
}

func TestReplayLeavesATenderThatIsRestrictedAlready(t *testing.T) {
	r := newReplayRig(t)
	tender := uuid.New()
	r.entries(restrictedEntry("e1", tender))
	r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender, Restricted: true}, nil)
	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Zero(t, rep.RestrictionsReplayed+rep.RestrictionsNotReplayed)
	assert.Empty(t, r.drafts)
	assert.Empty(t, r.events)
	assert.Empty(t, r.hooked)
}

func TestReplayListsARestrictionWithNoTenderIdAndGoesOn(t *testing.T) {
	r := newReplayRig(t)
	tender := uuid.New()
	r.entries(auditEntry("bad-1", "tender.restricted", map[string]any{"chain_seq": 1}), auditEntry("bad-2", "tender.restricted", "x"),
		restrictedEntry("bad-3", uuid.Nil), restrictedEntry("e1", tender))
	r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender}, nil)
	r.rs.EXPECT().Restrict(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender, Restricted: true}, true, nil)
	r.rs.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, tender).Return(nil, nil)
	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, 1, rep.RestrictionsReplayed)
	assert.Equal(t, 3, rep.RestrictionsNotReplayed)
	assert.Equal(t, []ReplayFinding{{ID: "bad-1", Reason: "the payload has no tender_id"}, {ID: "bad-2", Reason: "the payload has no tender_id"},
		{ID: "bad-3", Reason: "the payload has no tender_id"}}, rep.RestrictionsListed)
}

func TestReplayRestrictionThatFailsLeavesTheTenantForAnotherRunAndTheOthersDone(t *testing.T) {
	down := errors.New("database down")
	steps := map[string]func(r *replayRig, tender uuid.UUID){
		"the lock fails": func(r *replayRig, tender uuid.UUID) {
			r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, down)
		},
		"the flag cannot be set": func(r *replayRig, tender uuid.UUID) {
			r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender}, nil)
			r.rs.EXPECT().Restrict(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, false, down)
		},
		"the working departments cannot be read": func(r *replayRig, tender uuid.UUID) {
			r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender}, nil)
			r.rs.EXPECT().Restrict(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender}, true, nil)
			r.rs.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, tender).Return(nil, down)
		},
		"the outcome hook fails": func(r *replayRig, tender uuid.UUID) {
			r.job.replay.hooks = []RestrictedHook{hookOf{calls: &r.hooked, err: down}}
			r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender}, nil)
			r.rs.EXPECT().Restrict(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender}, true, nil)
		},
	}
	for name, setup := range steps {
		t.Run(name, func(t *testing.T) {
			r := newReplayRig(t)
			first, second := uuid.New(), uuid.New()
			r.entries(restrictedEntry("e1", first), restrictedEntry("e2", second))
			setup(r, first)
			r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, second).Return(lifecycle.Tender{ID: second, Restricted: true}, nil)
			rep, err := r.run(t)
			require.ErrorIs(t, err, down)
			assert.Zero(t, rep.RestrictionsReplayed, "a restriction whose transaction failed is not counted")
		})
	}
}

func TestReplayFilesAnErasureRequestAgainWithItsOriginalIdAndRequester(t *testing.T) {
	r := newReplayRig(t)
	req := userRequest(r.tenant)
	r.entries(requestedEntry("e1", req), requestedEntry("e2", req))
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)
	r.rs.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error) {
		assert.Equal(t, req.ID, got.ID)
		assert.Equal(t, req.RequestedBy, got.RequestedBy)
		assert.Equal(t, lifecycle.PrivacyPending, got.State)
		assert.Equal(t, r.tenant, got.TenantID)
		assert.Equal(t, req.SubjectUserID, got.SubjectUserID)
		got.CreatedAt = r.point
		return got, nil
	})
	// the second entry of the same request is read once
	// the replay of the request is followed by the check of the applied erasures: none here

	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, 1, rep.ErasureRequestsReplayed)
	require.Len(t, r.drafts, 1)
	d := r.drafts[0]
	assert.Equal(t, lifecycle.EntryErasureRequested, d.EntryType)
	assert.Equal(t, r.tenant, d.ChainKey, "the tenant chain")
	assert.Equal(t, evidence.JobActor("restore_reconciliation"), d.Actor)
	assert.Equal(t, "", d.Payload["auth_time"])
	assert.Equal(t, req.ID, d.Payload["request_id"])
	assert.Equal(t, req.RequestedBy, d.Payload["requested_by"])
	require.Len(t, r.events, 1)
	assert.Equal(t, lifecycle.EventErasureRequested, r.events[0].Type)
	assert.Equal(t, r.tenant, r.events[0].OrderingKey)
	assert.Equal(t, "restore_reconciliation", r.events[0].Job)
	assert.Equal(t, req.ID, r.events[0].Payload.(map[string]any)["request_id"])
}

func TestReplayLeavesAnErasureRequestTheDatabaseHolds(t *testing.T) {
	r := newReplayRig(t)
	req := userRequest(r.tenant)
	r.entries(requestedEntry("e1", req))
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(req, nil)
	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Zero(t, rep.ErasureRequestsReplayed+rep.ErasureRequestsNotReplayed)
	assert.Empty(t, r.drafts)
	assert.Empty(t, r.events)
}

func TestReplayListsAnErasureRequestTheRestoredDatabaseCannotHold(t *testing.T) {
	r := newReplayRig(t)
	tender, version, goneTender, goneVersion := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	noTender, noVersion := versionRequest(r.tenant, goneTender, version), versionRequest(r.tenant, tender, goneVersion)
	incomplete := userRequest(r.tenant)
	broken := requestedEntry("e3", incomplete)
	broken.Metadata = json.RawMessage(`{"request_id":"` + incomplete.ID.String() + `","subject_kind":"user","basis":"whim","reference":"TICKET-77"}`)
	notJSON := portlc.AuditEntry{ID: "e4", EntryType: "tender.erasure.requested", Metadata: json.RawMessage(`[`)}
	r.entries(requestedEntry("e1", noTender), requestedEntry("e2", noVersion), broken, notJSON)
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, gomock.Any()).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound).Times(2)
	r.rs.EXPECT().TenderExists(gomock.Any(), r.tenant, goneTender).Return(false, nil)
	r.rs.EXPECT().TenderExists(gomock.Any(), r.tenant, tender).Return(true, nil)
	r.rs.EXPECT().VersionCited(gomock.Any(), r.tenant, tender, goneVersion).Return(false, false, nil)

	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Zero(t, rep.ErasureRequestsReplayed)
	assert.Equal(t, 4, rep.ErasureRequestsNotReplayed)
	require.Len(t, rep.ErasureRequestsListed, 4)
	assert.Equal(t, ReplayFinding{ID: noTender.ID.String(), Reason: "the Tender does not exist"}, rep.ErasureRequestsListed[0])
	assert.Equal(t, ReplayFinding{ID: noVersion.ID.String(), Reason: "the document version does not exist"}, rep.ErasureRequestsListed[1])
	assert.Equal(t, incomplete.ID.String(), rep.ErasureRequestsListed[2].ID)
	assert.Contains(t, rep.ErasureRequestsListed[2].Reason, "basis")
	assert.NotContains(t, rep.ErasureRequestsListed[2].Reason, "TICKET-77")
	assert.Equal(t, "e4", rep.ErasureRequestsListed[3].ID, "a payload with no request id is named by its entry")
	assert.Empty(t, r.drafts)
}

func TestReplayFilesADocumentVersionRequestWhoseTenderAndVersionExist(t *testing.T) {
	r := newReplayRig(t)
	tender, version := uuid.New(), uuid.New()
	req := versionRequest(r.tenant, tender, version)
	r.entries(requestedEntry("e1", req))
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)
	r.rs.EXPECT().TenderExists(gomock.Any(), r.tenant, tender).Return(true, nil)
	r.rs.EXPECT().VersionCited(gomock.Any(), r.tenant, tender, version).Return(false, true, nil)
	r.rs.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error) {
		assert.Equal(t, &tender, got.TenderID)
		assert.Equal(t, &version, got.DocumentVersionID)
		assert.Equal(t, ptrOf("LEGAL-5"), got.LegalDeterminationRef)
		return got, nil
	})
	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, 1, rep.ErasureRequestsReplayed)
}

func TestReplayErasureRequestThatFailsLeavesTheTenantForAnotherRun(t *testing.T) {
	down := errors.New("database down")
	steps := map[string]func(r *replayRig, req lifecycle.PrivacyRequest){
		"the lookup fails": func(r *replayRig, req lifecycle.PrivacyRequest) {
			r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, down)
		},
		"the insert fails": func(r *replayRig, req lifecycle.PrivacyRequest) {
			r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)
			r.rs.EXPECT().TenderExists(gomock.Any(), r.tenant, *req.TenderID).Return(true, nil)
			r.rs.EXPECT().VersionCited(gomock.Any(), r.tenant, *req.TenderID, *req.DocumentVersionID).Return(false, true, nil)
			r.rs.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).Return(lifecycle.PrivacyRequest{}, down)
		},
		"the Tender lookup fails": func(r *replayRig, req lifecycle.PrivacyRequest) {
			r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)
			r.rs.EXPECT().TenderExists(gomock.Any(), r.tenant, *req.TenderID).Return(false, down)
		},
		"the version lookup fails": func(r *replayRig, req lifecycle.PrivacyRequest) {
			r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)
			r.rs.EXPECT().TenderExists(gomock.Any(), r.tenant, *req.TenderID).Return(true, nil)
			r.rs.EXPECT().VersionCited(gomock.Any(), r.tenant, *req.TenderID, *req.DocumentVersionID).Return(false, false, down)
		},
	}
	for name, setup := range steps {
		t.Run(name, func(t *testing.T) {
			r := newReplayRig(t)
			req := versionRequest(r.tenant, uuid.New(), uuid.New())
			r.entries(requestedEntry("e1", req))
			setup(r, req)
			rep, err := r.run(t)
			require.ErrorIs(t, err, down)
			assert.Zero(t, rep.ErasureRequestsReplayed+rep.ErasureRequestsNotReplayed)
		})
	}
}

func TestReplayChecksTheAppliedErasuresAfterTheRequestsAreFiled(t *testing.T) {
	r := newReplayRig(t)
	req := userRequest(r.tenant)
	pending, completed, lost := uuid.New(), uuid.New(), uuid.New()
	r.entries(appliedEntry("a1", req.ID), appliedEntry("a2", pending), appliedEntry("a3", completed), appliedEntry("a4", lost),
		appliedEntry("a5", lost), auditEntry("a6", "tender.erasure.applied", map[string]any{"counts": 1}), requestedEntry("e1", req))
	gomock.InOrder(
		r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound),
		r.rs.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error) {
			return got, nil
		}),
		r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, req.ID).Return(req, nil),
	)
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, pending).Return(lifecycle.PrivacyRequest{State: lifecycle.PrivacyPending}, nil)
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, completed).Return(lifecycle.PrivacyRequest{State: lifecycle.PrivacyCompleted}, nil)
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, lost).Return(lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound)

	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, 1, rep.ErasureRequestsReplayed)
	assert.Equal(t, 2, rep.ErasuresUnresolved, "a request nothing holds, and an entry with no request id")
	assert.Equal(t, []ReplayFinding{
		{ID: lost.String(), Reason: "the database holds no request"}, {ID: "a6", Reason: "the payload has no request_id"},
	}, rep.ErasuresListed)
	assert.Len(t, r.drafts, 1, "an applied erasure is never acted on")
}

func TestReplayAppliedErasureLookupThatFailsLeavesTheTenantForAnotherRun(t *testing.T) {
	r := newReplayRig(t)
	id, down := uuid.New(), errors.New("database down")
	r.entries(appliedEntry("a1", id))
	r.rs.EXPECT().PrivacyRequest(gomock.Any(), r.tenant, id).Return(lifecycle.PrivacyRequest{}, down)
	rep, err := r.run(t)
	require.ErrorIs(t, err, down)
	assert.Zero(t, rep.ErasuresUnresolved)
}

func TestReplayOnlyListsTheDeparturesTheAuditLogHolds(t *testing.T) {
	r := newReplayRig(t)
	r.entries(
		auditEntry("d1", "tender.tenant_key.destroyed", map[string]any{"key_name": "tender-tenant-1", "reason": "tenant_departure", "destroyed_at": "2026-12-03T08:02:00Z"}),
		auditEntry("d2", "tender.tenant_key.destroyed", "not an object"))
	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, 2, rep.Departures)
	assert.Equal(t, []LostDeparture{
		{EntryID: "d1", KeyName: "tender-tenant-1", RecordedAt: "2026-12-03T08:02:00Z"},
		{EntryID: "d2", RecordedAt: "2026-12-03T08:01:00Z"},
	}, rep.DeparturesListed, "an entry that states no time is listed at its own")
	assert.Empty(t, r.drafts)
	assert.Empty(t, r.events)
}

func TestReplayListsEachKeyOfAnAuthorisedDestructionOnce(t *testing.T) {
	r := newReplayRig(t)
	const authorized, destroyed = "tender.tenant_key.destruction_authorized", "tender.tenant_key.destroyed"
	r.entries(
		auditEntry("a1", authorized, map[string]any{"key_name": "records", "approved_at": "2026-12-03T07:00:00Z"}),
		auditEntry("a2", authorized, map[string]any{"key_name": "documents", "approved_at": "2026-12-03T07:00:00Z"}),
		auditEntry("d1", destroyed, map[string]any{"key_name": "records", "destroyed_at": "2026-12-03T08:00:00Z"}))

	rep, err := r.run(t)

	require.NoError(t, err)
	assert.Equal(t, 2, rep.Departures)
	assert.Equal(t, []LostDeparture{
		{EntryID: "d1", KeyName: "records", RecordedAt: "2026-12-03T08:00:00Z"},
		{EntryID: "a2", KeyName: "documents", RecordedAt: "2026-12-03T07:00:00Z"},
	}, rep.DeparturesListed, "a destruction stopped before its key was confirmed gone is listed from its authorisation")
}

func TestReplayNamesAtMostFiftyOfEachFinding(t *testing.T) {
	r := newReplayRig(t)
	var es []portlc.AuditEntry
	for i := range replayListed + 7 {
		tender := uuid.New()
		es = append(es, restrictedEntry(fmt.Sprintf("r%d", i), tender),
			auditEntry(fmt.Sprintf("d%d", i), "tender.tenant_key.destroyed", map[string]any{"key_name": fmt.Sprintf("k%d", i)}))
		r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
	}
	r.entries(es...)
	rep, err := r.run(t)
	require.NoError(t, err)
	assert.Equal(t, replayListed+7, rep.RestrictionsNotReplayed)
	assert.Len(t, rep.RestrictionsListed, replayListed)
	assert.Equal(t, replayListed+7, rep.Departures)
	assert.Len(t, rep.DeparturesListed, replayListed)
}

func TestReplayWithAnUnreadableAuditLogReportsItAndChangesNothing(t *testing.T) {
	r := newReplayRig(t)
	r.audit.EXPECT().TenantEntries(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).Return(nil, errors.New("audit log answered 503"))
	rep, err := r.run(t)
	require.Error(t, err)
	assert.True(t, rep.AuditLogUnreadable)
	assert.Equal(t, "audit log answered 503", rep.AuditLogUnreadableReason)
	assert.Empty(t, r.drafts)
}

func TestRestoreRecomputesTheChainsWhateverTheReplayDid(t *testing.T) {
	r := newReplayRig(t)
	r.repaired()
	var order []string
	down := errors.New("audit log answered 503")
	r.audit.EXPECT().TenantEntries(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, time.Time, []string) ([]portlc.AuditEntry, error) {
			order = append(order, "replay")
			return nil, down
		})
	r.job.WithChains(chainsOf{report: svcevidence.Report{Chains: 3}, calls: &order})
	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.Error(t, err, "the tenant is left for another run")
	require.Len(t, reports, 1)
	assert.Equal(t, []string{"replay", "chains"}, order, "the replay comes before the recompute, and the recompute runs after its failure")
	assert.Equal(t, 3, reports[0].ChainsVerified)
	assert.True(t, reports[0].AuditLogUnreadable)
}

func TestRestoreReplaysOnEveryRunWhetherOrNotRestoreAppliedIsNew(t *testing.T) {
	r := newReplayRig(t)
	r.repaired()
	tender := uuid.New()
	r.entries(restrictedEntry("e1", tender))
	r.rs.EXPECT().GetForUpdate(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender, Restricted: true}, nil)
	reports, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	assert.False(t, reports[0].RestoreApplied, "RestoreApplied was recorded by an earlier run")
	assert.Zero(t, reports[0].RestrictionsReplayed)
}

func TestRestoreReportLogsIdentifiersOnly(t *testing.T) {
	r := newReplayRig(t)
	r.repaired()
	req := userRequest(r.tenant)
	broken := requestedEntry("e1", req)
	broken.Metadata = json.RawMessage(`{"request_id":"` + req.ID.String() + `","subject_kind":"user","basis":"whim","reference":"SECRET-TICKET"}`)
	r.entries(broken)
	ctrl := gomock.NewController(t)
	logger := mocks.NewMockLogger(ctrl)
	var logged []string
	logger.EXPECT().Info(gomock.Any(), gomock.Any()).Do(func(msg string, fields map[string]any) {
		logged = append(logged, fmt.Sprint(msg, fields))
	}).AnyTimes()
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	r.job.log = logger
	_, err := r.job.RunOnce(context.Background(), r.point)
	require.NoError(t, err)
	require.NotEmpty(t, logged)
	for _, l := range logged {
		assert.NotContains(t, l, "SECRET-TICKET")
	}
	assert.Contains(t, logged[len(logged)-1], req.ID.String())
}

func TestRestoreNotCoveredNoLongerNamesTheAuditLogReads(t *testing.T) {
	for _, line := range notCovered {
		assert.NotContains(t, line, "no tenant entry read")
	}
	assert.Contains(t, notCovered[len(notCovered)-1], "destruction")
}

func TestRestoreReturnsBothTheReplayAndTheChainFailure(t *testing.T) {
	r := newReplayRig(t)
	r.store.EXPECT().LiveInstances(gomock.Any(), r.tenant).Return(nil, nil)
	r.store.EXPECT().RestoreAppliedRecorded(gomock.Any(), r.tenant, gomock.Any()).Return(true, nil)
	r.noEngineGaps()
	replay, chains := errors.New("audit log answered 503"), errors.New("chain read failed")
	r.audit.EXPECT().TenantEntries(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).Return(nil, replay)
	var calls []string
	r.job.WithChains(chainsOf{err: chains, calls: &calls})

	_, err := r.job.tenant(context.Background(), r.tenant, r.point)

	require.ErrorIs(t, err, replay)
	require.ErrorIs(t, err, chains)
}
