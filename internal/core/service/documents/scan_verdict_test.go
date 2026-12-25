package documents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type verdictRig struct {
	store   *docmocks.MockScanStore
	tenders *lifecyclemocks.MockTenderAccess
	ledger  *mocks.MockEvidenceLog
	outbox  *mocks.MockOutbox
	hooks   *docmocks.MockAuthoringHooks
	s       *ScanVerdicts
	tenant  uuid.UUID
	events  []port.Event
}

func newVerdictRig(t *testing.T) *verdictRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	log := mocks.NewMockLogger(ctrl)
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	r := &verdictRig{
		store: docmocks.NewMockScanStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		ledger: mocks.NewMockEvidenceLog(ctrl), outbox: mocks.NewMockOutbox(ctrl), hooks: docmocks.NewMockAuthoringHooks(ctrl), tenant: uuid.New(),
	}
	r.ledger.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.False(t, d.OccurredAt.IsZero(), "an entry without its time is refused")
		return evidence.Entry{}, nil
	}).AnyTimes()
	r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		r.events = append(r.events, events...)
		return nil
	}).AnyTimes()
	r.s = NewScanVerdicts(passThrough(ctrl), r.store, r.tenders, r.ledger, r.outbox, port.NopMetrics{}, log, 3).WithAuthoring(r.hooks)
	return r
}

// request is a stored request for a file, and the answer that matches it.
func (r *verdictRig) request(kind string, state documents.ScanState, reason string) (documents.ScanRequestRecord, documents.ScanVerdict) {
	rec := documents.ScanRequestRecord{RequestID: uuid.New(), TargetKind: kind, TargetID: uuid.New(), ObjectKey: "staging/k",
		ObjectVersionID: "s1", ContentHash: "h"}
	v := documents.ScanVerdict{RequestID: rec.RequestID, ObjectKey: rec.ObjectKey, ObjectVersionID: rec.ObjectVersionID, SHA256: "h",
		State: state, Reason: reason, Engine: "e"}
	return rec, v
}

func (r *verdictRig) version(rec documents.ScanRequestRecord, tender *uuid.UUID) documents.Version {
	request, at := rec.RequestID, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	return documents.Version{ID: rec.TargetID, TenantID: r.tenant, TenderID: tender, DocumentID: uuid.New(), ObjectKey: "k",
		ScanState: documents.ScanPending, ScanRequestID: &request, ScanRequestedAt: &at, IngestState: documents.IngestReceived}
}

func TestScanVerdictPrepareFailures(t *testing.T) {
	regime := "public"
	for name, set := range map[string]func(r *verdictRig, rec documents.ScanRequestRecord){
		"the request read": func(r *verdictRig, _ documents.ScanRequestRecord) {
			r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, gomock.Any()).Return(documents.ScanRequestRecord{}, assert.AnError)
		},
		"the version read": func(r *verdictRig, rec documents.ScanRequestRecord) {
			r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, gomock.Any()).Return(rec, nil)
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(documents.Version{}, assert.AnError)
		},
		"the Tender lock": func(r *verdictRig, rec documents.ScanRequestRecord) {
			tender := uuid.New()
			r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, gomock.Any()).Return(rec, nil)
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(r.version(rec, &tender), nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{Regime: &regime}, assert.AnError)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t)
			rec, v := r.request(documents.TargetDocumentVersion, documents.ScanUnscannable, "too_large")
			set(r, rec)
			_, err := r.s.Prepare(context.Background(), r.tenant, v)
			assert.ErrorIs(t, err, assert.AnError)
		})
	}
	t.Run("a resolve that cannot prepare applies nothing", func(t *testing.T) {
		r := newVerdictRig(t)
		r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, gomock.Any()).Return(documents.ScanRequestRecord{}, assert.AnError)
		assert.ErrorIs(t, r.s.Resolve(context.Background(), r.tenant, documents.ScanVerdict{}), assert.AnError)
	})
}

// §7.2.22 step 8: the file closes even when the required-document check cannot be prepared.
func TestScanVerdictBlockedTenderFile(t *testing.T) {
	regime, uploader := "public", uuid.New()
	for name, prepare := range map[string]error{"with the check": nil, "without the profile": assert.AnError} {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t)
			rec, v := r.request(documents.TargetDocumentVersion, documents.ScanUnscannable, "too_large")
			tender := uuid.New()
			version := r.version(rec, &tender)
			r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, rec.RequestID).Return(rec, nil)
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil).Times(2)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{Regime: &regime}, nil).Times(2)
			r.hooks.EXPECT().PrepareRequiredDocuments(gomock.Any(), r.tenant, &regime).Return(profile.RequiredDocumentsInput{}, prepare)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
			r.store.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, "k").Return([]documents.Version{version}, nil)
			blocked := version
			blocked.IngestState = documents.IngestQuarantined
			r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, version.ID,
				portdoc.Block{State: documents.ScanUnscannable, Reason: "too_large", Engine: "e"}).Return(blocked, nil)
			r.store.EXPECT().Uploader(gomock.Any(), r.tenant, tender, version.ID).Return(&uploader, nil)
			if prepare == nil {
				r.hooks.EXPECT().CheckRequiredDocuments(gomock.Any(), gomock.Any(), tender, gomock.Any()).Return(nil)
			}
			r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanUnscannable, gomock.Any()).Return(nil)

			require.NoError(t, r.s.Resolve(context.Background(), r.tenant, v))

			require.Len(t, r.events, 1)
			assert.Equal(t, documents.EventDocumentQuarantined, r.events[0].Type)
		})
	}
}

// §7.2.22 step 8: a restricted Tender names nobody, and a version on a held handover tells nobody.
func TestScanVerdictNotice(t *testing.T) {
	uploader, handover, tender := uuid.New(), uuid.New(), uuid.New()
	for name, c := range map[string]struct {
		version documents.Version
		tender  lifecycle.Tender
		events  int
		err     error
	}{
		"a restricted Tender":  {version: documents.Version{TenderID: &tender}, tender: lifecycle.Tender{Restricted: true}, events: 1},
		"a tenant-level file":  {events: 1},
		"a held handover":      {version: documents.Version{HandoverID: &handover}},
		"the uploader is lost": {err: assert.AnError},
	} {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t)
			v := c.version
			v.ID, v.TenantID = uuid.New(), r.tenant
			r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, v.ID, gomock.Any()).Return(v, nil)
			if c.events > 0 || c.err != nil {
				r.store.EXPECT().Uploader(gomock.Any(), r.tenant, gomock.Any(), v.ID).Return(&uploader, c.err)
			}

			err := r.s.block(context.Background(), c.tender, v, portdoc.Block{})

			assert.ErrorIs(t, err, c.err)
			require.Len(t, r.events, c.events)
			if name == "a restricted Tender" {
				assert.Empty(t, r.events[0].Payload.(map[string]any)["recipients"])
			}
		})
	}
	t.Run("a version already infected is left", func(t *testing.T) {
		r := newVerdictRig(t)
		r.store.EXPECT().BlockVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, documents.ErrNotFound)
		require.NoError(t, r.s.block(context.Background(), lifecycle.Tender{}, documents.Version{}, portdoc.Block{}))
		assert.Empty(t, r.events)
	})
}

// §7.2.22 step 7: a failure under its bound ends the attempt and changes nothing else.
func TestScanVerdictRetriedFailureUnderItsBound(t *testing.T) {
	r := newVerdictRig(t)
	rec, v := r.request(documents.TargetDocumentVersion, documents.ScanFailed, documents.ReasonEngineError)
	version := r.version(rec, nil)
	r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
	r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
	r.store.EXPECT().EndScanAttempt(gomock.Any(), r.tenant, version.ID, rec.RequestID, true).Return(1, nil)
	r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanFailed, documents.ReasonEngineError).Return(nil)

	require.NoError(t, r.s.Apply(context.Background(), r.tenant, PreparedVerdict{verdict: v, request: rec, known: true}))
}

func TestScanVerdictAnswerThatNoLongerApplies(t *testing.T) {
	for name, set := range map[string]func(r *verdictRig, rec documents.ScanRequestRecord){
		"the version is gone": func(r *verdictRig, rec documents.ScanRequestRecord) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(documents.Version{}, documents.ErrNotFound)
		},
		"a later request is open": func(r *verdictRig, rec documents.ScanRequestRecord) {
			version := r.version(rec, nil)
			other := uuid.New()
			version.ScanRequestID = &other
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
		},
		"the attempt ended already": func(r *verdictRig, rec documents.ScanRequestRecord) {
			version := r.version(rec, nil)
			version.ScanRequestedAt = nil
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(version, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t)
			rec, v := r.request(documents.TargetDocumentVersion, documents.ScanFailed, documents.ReasonEngineError)
			set(r, rec)
			require.NoError(t, r.s.Apply(context.Background(), r.tenant, PreparedVerdict{verdict: v, request: rec, known: true}))
		})
	}
}

// fileRig is a verdictRig with the Deliverable files of §7.3.7 and one pending file of a Tender.
type fileRig struct {
	*verdictRig
	files  *docmocks.MockFileStore
	moves  *docmocks.MockFileHooks
	tender uuid.UUID
}

func newFileRig(t *testing.T) *fileRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &fileRig{verdictRig: newVerdictRig(t), files: docmocks.NewMockFileStore(ctrl), moves: docmocks.NewMockFileHooks(ctrl), tender: uuid.New()}
	r.s.WithFiles(r.files, r.moves)
	return r
}

func (r *fileRig) file(rec documents.ScanRequestRecord, state documents.ScanState) documents.Version {
	v := r.version(rec, &r.tender)
	v.File, v.ScanState = true, state
	return v
}

// locked expects the reads and locks of one verdict on the claimed file and the version that shares its upload.
func (r *fileRig) locked(v documents.Version, sharers []documents.Version) {
	r.files.EXPECT().Get(gomock.Any(), r.tenant, v.ID).Return(v, nil).AnyTimes()
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(lifecycle.Tender{ID: r.tender}, nil)
	r.moves.EXPECT().LockFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{v.ID}).Return(nil)
	r.files.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, v.ObjectKey).Return(sharers, nil).MinTimes(1)
}

// §7.3.7 step 11: a clean answer clears every version of the upload and writes nothing else.
func TestScanVerdictCleanFileStaysPendingUntilStored(t *testing.T) {
	r := newFileRig(t)
	rec, v := r.request(documents.TargetContentVersion, documents.ScanClean, "")
	claimed := r.file(rec, documents.ScanPending)
	second := claimed
	second.ID = uuid.New()
	r.locked(claimed, []documents.Version{claimed, second})
	r.files.EXPECT().MarkScanClean(gomock.Any(), r.tenant, claimed.ID, "e").Return(nil)
	r.files.EXPECT().MarkScanClean(gomock.Any(), r.tenant, second.ID, "e").Return(nil)
	r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanClean, gomock.Any()).Return(nil)

	require.NoError(t, r.s.Apply(context.Background(), r.tenant, PreparedVerdict{verdict: v, request: rec, known: true}))

	assert.Empty(t, r.events)
}

// §7.3.7 step 13: a blocking answer closes every version of the upload and hands them to the Authoring module.
func TestScanVerdictBlockingAnswerClosesTheUpload(t *testing.T) {
	r := newFileRig(t)
	rec, v := r.request(documents.TargetContentVersion, documents.ScanUnscannable, "too_large")
	claimed := r.file(rec, documents.ScanPending)
	notice := authoring.FileNotice{Users: map[uuid.UUID][]uuid.UUID{claimed.ID: {uuid.New()}}}
	r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, rec.RequestID).Return(rec, nil)
	r.locked(claimed, []documents.Version{claimed})
	r.moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{claimed.ID}).Return(notice, nil)
	r.files.EXPECT().Block(gomock.Any(), r.tenant, claimed.ID,
		portdoc.Block{State: documents.ScanUnscannable, Reason: "too_large", Engine: "e"}).Return(nil)
	r.moves.EXPECT().FilesBlocked(gomock.Any(), r.tenant, r.tender, []uuid.UUID{claimed.ID}, []uuid.UUID(nil), "too_large", notice).Return(nil)
	r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanUnscannable, gomock.Any()).Return(nil)

	require.NoError(t, r.s.Resolve(context.Background(), r.tenant, v))
}

// §7.2.22 step 5: a failed scan is tried again before it blocks a file.
func TestScanVerdictRetriedFailureOfAFileCountsItsAttempt(t *testing.T) {
	r := newFileRig(t)
	rec, v := r.request(documents.TargetContentVersion, documents.ScanFailed, documents.ReasonEngineError)
	claimed := r.file(rec, documents.ScanPending)
	r.locked(claimed, []documents.Version{claimed})
	r.files.EXPECT().EndScanAttempt(gomock.Any(), r.tenant, claimed.ID, rec.RequestID, true).Return(1, nil)
	r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanFailed, gomock.Any()).Return(nil)

	require.NoError(t, r.s.Apply(context.Background(), r.tenant, PreparedVerdict{verdict: v, request: rec, known: true}))
}

func TestScanVerdictAnswerThatNoLongerAppliesToAFile(t *testing.T) {
	cleared := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	for name, change := range map[string]func(v *documents.Version){
		"cleared already":   func(v *documents.Version) { v.ScanClearedAt = &cleared },
		"a later request":   func(v *documents.Version) { v.ScanRequestID = new(uuid.New()) },
		"no longer pending": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := newFileRig(t)
			rec, v := r.request(documents.TargetContentVersion, documents.ScanClean, "")
			claimed := r.file(rec, documents.ScanPending)
			sharers := []documents.Version{}
			if change != nil {
				change(&claimed)
				sharers = append(sharers, claimed)
			}
			r.locked(claimed, sharers)

			require.NoError(t, r.s.Apply(context.Background(), r.tenant, PreparedVerdict{verdict: v, request: rec, known: true}))
		})
	}
}

// §7.2.22 step 3: a missing staging object closes every version of the upload.
func TestScanVerdictBlockMissingFile(t *testing.T) {
	r := newFileRig(t)
	rec := documents.ScanRequestRecord{RequestID: uuid.New(), TargetID: uuid.New()}
	claimed := r.file(rec, documents.ScanPending)
	claimed.ScanRequestID, claimed.ScanRequestedAt = nil, nil
	r.locked(claimed, []documents.Version{claimed})
	r.moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{claimed.ID}).Return(authoring.FileNotice{}, assert.AnError)
	r.files.EXPECT().Block(gomock.Any(), r.tenant, claimed.ID,
		portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonObjectMissing}).Return(nil)
	r.moves.EXPECT().FilesBlocked(gomock.Any(), r.tenant, r.tender, []uuid.UUID{claimed.ID}, []uuid.UUID(nil),
		documents.ReasonObjectMissing, authoring.FileNotice{}).Return(nil)

	require.NoError(t, r.s.BlockMissing(context.Background(), claimed))
}

// §7.3.7 step 13: an infected answer reaches a file that was already clean, which is late, and passes one already
// infected.
func TestScanVerdictInfectedReachesCleanFiles(t *testing.T) {
	r := newFileRig(t)
	rec, v := r.request(documents.TargetContentVersion, documents.ScanInfected, "")
	clean, done := uuid.New(), uuid.New()
	refs := []portdoc.ContentRef{
		{Kind: documents.TargetContentVersion, ID: clean, TenderID: &r.tender},
		{Kind: documents.TargetContentVersion, ID: done, TenderID: &r.tender},
	}
	gomock.InOrder(
		r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return(refs, nil),
		r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return(nil, nil),
	)
	r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, rec.RequestID).Return(rec, nil)
	r.moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{clean, done}).Return(authoring.FileNotice{}, nil)
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(lifecycle.Tender{ID: r.tender}, nil).AnyTimes()
	r.moves.EXPECT().LockFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{clean, done}).Return(nil)
	r.files.EXPECT().GetForUpdate(gomock.Any(), r.tenant, clean).Return(documents.Version{ID: clean, ScanState: documents.ScanClean}, nil)
	r.files.EXPECT().GetForUpdate(gomock.Any(), r.tenant, done).Return(documents.Version{ID: done, ScanState: documents.ScanInfected}, nil)
	r.files.EXPECT().Block(gomock.Any(), r.tenant, clean, gomock.Any()).Return(nil)
	r.moves.EXPECT().FilesBlocked(gomock.Any(), r.tenant, r.tender, []uuid.UUID{clean}, []uuid.UUID{clean},
		documents.ReasonMalwareFound, authoring.FileNotice{}).Return(nil)
	r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanInfected, gomock.Any()).Return(nil)

	require.NoError(t, r.s.Resolve(context.Background(), r.tenant, v))
}

// §7.2.22 step 9: an infected answer reaches every file with the bytes, one transaction per Tender, and withdraws what
// ingestion was told of.
// §7.2.22 step 3: what a missing staging object blocks, and when nothing is left to block.
func TestScanVerdictBlockMissing(t *testing.T) {
	rec := documents.ScanRequestRecord{RequestID: uuid.New(), TargetID: uuid.New()}
	open := func(r *verdictRig) documents.Version {
		v := r.version(rec, nil)
		v.ScanRequestID, v.ScanRequestedAt = nil, nil
		return v
	}
	for name, c := range map[string]struct {
		expect func(*verdictRig)
		err    bool
	}{
		"gone before the block": {expect: func(r *verdictRig) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(documents.Version{}, documents.ErrNotFound)
		}},
		"unreadable": {err: true, expect: func(r *verdictRig) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(documents.Version{}, assert.AnError)
		}},
		"gone under the lock": {expect: func(r *verdictRig) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(open(r), nil).Times(2)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(documents.Version{}, documents.ErrNotFound)
		}},
		"an attempt opened meanwhile is left to it": {expect: func(r *verdictRig) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(open(r), nil).Times(2)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(r.version(rec, nil), nil)
		}},
		"sharers unreadable": {err: true, expect: func(r *verdictRig) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(open(r), nil).Times(2)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(open(r), nil)
			r.store.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, "k").Return(nil, assert.AnError)
		}},
		"a block that fails": {err: true, expect: func(r *verdictRig) {
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(open(r), nil).Times(2)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(open(r), nil)
			r.store.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, "k").Return([]documents.Version{open(r)}, nil)
			r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, rec.TargetID, gomock.Any()).Return(documents.Version{}, assert.AnError)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t)
			c.expect(r)

			err := r.s.BlockMissing(context.Background(), documents.Version{TenantID: r.tenant, ID: rec.TargetID})

			assert.Equal(t, c.err, err != nil, "%v", err)
			assert.Empty(t, r.events)
		})
	}
	t.Run("a Tender file is checked against the required documents", func(t *testing.T) {
		r := newVerdictRig(t)
		tender, regime := uuid.New(), "works"
		v := r.version(rec, &tender)
		v.ScanRequestID, v.ScanRequestedAt = nil, nil
		blocked := v
		blocked.ScanState, blocked.IngestState = documents.ScanFailed, documents.IngestQuarantined
		r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender, Regime: &regime}, nil).Times(2)
		r.hooks.EXPECT().PrepareRequiredDocuments(gomock.Any(), r.tenant, &regime).Return(profile.RequiredDocumentsInput{}, nil)
		r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(v, nil).Times(2)
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(v, nil)
		r.store.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, "k").Return([]documents.Version{v}, nil)
		r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, rec.TargetID,
			portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonObjectMissing}).Return(blocked, nil)
		r.store.EXPECT().Uploader(gomock.Any(), r.tenant, tender, rec.TargetID).Return(nil, nil)
		r.hooks.EXPECT().CheckRequiredDocuments(gomock.Any(), gomock.Any(), tender, gomock.Any()).Return(nil)

		require.NoError(t, r.s.BlockMissing(context.Background(), documents.Version{TenantID: r.tenant, ID: rec.TargetID}))

		assert.Len(t, r.events, 1)
	})
	t.Run("a Tender that cannot be locked", func(t *testing.T) {
		r := newVerdictRig(t)
		tender := uuid.New()
		r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(r.version(rec, &tender), nil).Times(2)
		gomock.InOrder(
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, nil),
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, assert.AnError),
		)

		assert.ErrorIs(t, r.s.BlockMissing(context.Background(), documents.Version{TenantID: r.tenant, ID: rec.TargetID}), assert.AnError)
	})
}

// §7.2.22 step 7: a mail filed after its held version was read is blocked with that Tender locked, so a restricted
// Tender names no uploader.
func TestScanVerdictRunsAgainWhenTheMailIsFiledMeanwhile(t *testing.T) {
	uploader, handover := uuid.New(), uuid.New()
	setup := func(t *testing.T) (*verdictRig, documents.ScanRequestRecord, documents.ScanVerdict, documents.Version, documents.Version) {
		r := newVerdictRig(t)
		rec, v := r.request(documents.TargetDocumentVersion, documents.ScanUnscannable, "too_large")
		tender := uuid.New()
		held := r.version(rec, nil)
		held.HandoverID = &handover
		filed := held
		filed.TenderID = &tender
		r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{ID: tender, Restricted: true}, nil).AnyTimes()
		return r, rec, v, held, filed
	}
	blocks := func(r *verdictRig, filed documents.Version, b portdoc.Block) {
		r.store.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, "k").Return([]documents.Version{filed}, nil)
		blocked := filed
		blocked.IngestState = documents.IngestQuarantined
		r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, filed.ID, b).Return(blocked, nil)
		r.store.EXPECT().Uploader(gomock.Any(), r.tenant, *filed.TenderID, filed.ID).Return(&uploader, nil)
	}
	unnamed := func(t *testing.T, r *verdictRig) {
		require.Len(t, r.events, 1)
		assert.Empty(t, r.events[0].Payload.(map[string]any)["recipients"])
	}

	t.Run("a resolved answer", func(t *testing.T) {
		r, rec, v, held, filed := setup(t)
		r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, rec.RequestID).Return(rec, nil).Times(2)
		gomock.InOrder(
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(held, nil).Times(2),
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(filed, nil).Times(2),
		)
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(filed, nil).Times(2)
		blocks(r, filed, portdoc.Block{State: documents.ScanUnscannable, Reason: "too_large", Engine: "e"})
		r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanUnscannable, gomock.Any()).Return(nil)

		require.NoError(t, r.s.Resolve(context.Background(), r.tenant, v))

		unnamed(t, r)
	})

	t.Run("a missing staging object", func(t *testing.T) {
		r, rec, _, held, filed := setup(t)
		held.ScanRequestID, held.ScanRequestedAt, filed.ScanRequestID, filed.ScanRequestedAt = nil, nil, nil, nil
		gomock.InOrder(
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(held, nil).Times(2),
			r.store.EXPECT().Get(gomock.Any(), r.tenant, rec.TargetID).Return(filed, nil).Times(2),
		)
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, rec.TargetID).Return(filed, nil).Times(2)
		blocks(r, filed, portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonObjectMissing})

		require.NoError(t, r.s.BlockMissing(context.Background(), documents.Version{TenantID: r.tenant, ID: rec.TargetID}))

		unnamed(t, r)
	})
}

func TestScanVerdictInfectedSpread(t *testing.T) {
	r := newVerdictRig(t)
	rec, v := r.request(documents.TargetDocumentVersion, documents.ScanInfected, "")
	v.Threats = []string{"Eicar"}
	tender, announced := uuid.New(), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	regime, purpose := "public", documents.PurposeLibraryItem
	filed := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, AnnouncedAt: &announced}
	library := documents.Version{ID: uuid.New(), TenantID: r.tenant, TenantLevel: true, TenantPurpose: &purpose, AnnouncedAt: &announced}
	moved := documents.Version{ID: uuid.New(), TenantID: r.tenant, ScanState: documents.ScanInfected}
	content := uuid.New()
	ctrl := gomock.NewController(t)
	files, moves := docmocks.NewMockFileStore(ctrl), docmocks.NewMockFileHooks(ctrl)
	r.s.WithFiles(files, moves)
	moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, tender, []uuid.UUID{content}).Return(authoring.FileNotice{}, nil)
	moves.EXPECT().LockFiles(gomock.Any(), r.tenant, tender, []uuid.UUID{content}).Return(nil)
	files.EXPECT().GetForUpdate(gomock.Any(), r.tenant, content).Return(documents.Version{ID: content, ScanState: documents.ScanPending}, nil)
	files.EXPECT().Block(gomock.Any(), r.tenant, content, gomock.Any()).Return(nil)
	moves.EXPECT().FilesBlocked(gomock.Any(), r.tenant, tender, []uuid.UUID{content}, []uuid.UUID(nil), documents.ReasonMalwareFound,
		authoring.FileNotice{}).Return(nil)

	r.store.EXPECT().ScanRequest(gomock.Any(), r.tenant, rec.RequestID).Return(rec, nil)
	gomock.InOrder(
		r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return([]portdoc.ContentRef{
			{Kind: documents.TargetDocumentVersion, ID: library.ID},
			{Kind: documents.TargetDocumentVersion, ID: moved.ID},
			{Kind: documents.TargetContentVersion, ID: content, TenderID: &tender},
			{Kind: documents.TargetDocumentVersion, ID: filed.ID, TenderID: &tender},
		}, nil),
		r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return(nil, nil),
	)
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{Regime: &regime}, nil).Times(2)
	r.hooks.EXPECT().PrepareRequiredDocuments(gomock.Any(), r.tenant, &regime).Return(profile.RequiredDocumentsInput{}, nil)
	r.hooks.EXPECT().CheckRequiredDocuments(gomock.Any(), gomock.Any(), tender, gomock.Any()).Return(nil)
	for _, doc := range []documents.Version{library, moved, filed} {
		r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, doc.ID).Return(doc, nil)
	}
	r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, library.ID, gomock.Any()).Return(library, nil)
	r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, filed.ID, gomock.Any()).Return(filed, nil)
	r.store.EXPECT().Uploader(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).Return(nil, nil).Times(2)
	r.store.EXPECT().RecordScanVerdict(gomock.Any(), r.tenant, rec.RequestID, documents.ScanInfected, gomock.Any()).Return(nil)

	require.NoError(t, r.s.Resolve(context.Background(), r.tenant, v))

	types := map[string]int{}
	for _, e := range r.events {
		types[e.Type]++
	}
	assert.Equal(t, map[string]int{documents.EventDocumentQuarantined: 2, documents.EventDocumentDeleted: 1, documents.EventDocumentPurged: 1}, types)
}

func TestScanVerdictInfectedSpreadFailures(t *testing.T) {
	tender, regime := uuid.New(), "public"
	ref := portdoc.ContentRef{Kind: documents.TargetDocumentVersion, ID: uuid.New(), TenderID: &tender}
	for name, set := range map[string]func(r *verdictRig){
		"the selection": func(r *verdictRig) {
			r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return(nil, assert.AnError)
		},
		"the first Tender lock": func(r *verdictRig) {
			r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return([]portdoc.ContentRef{ref}, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, assert.AnError)
		},
		"the second Tender lock": func(r *verdictRig) {
			r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return([]portdoc.ContentRef{ref}, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{Regime: &regime}, assert.AnError)
		},
		"the version lock": func(r *verdictRig) {
			r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return([]portdoc.ContentRef{ref}, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, nil).Times(2)
			r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, ref.ID).Return(documents.Version{}, assert.AnError)
		},
		"a Deliverable write": func(r *verdictRig) {
			content := portdoc.ContentRef{Kind: documents.TargetContentVersion, ID: uuid.New(), TenderID: &tender}
			ctrl := gomock.NewController(t)
			files, moves := docmocks.NewMockFileStore(ctrl), docmocks.NewMockFileHooks(ctrl)
			r.s.WithFiles(files, moves)
			r.store.EXPECT().UninfectedContent(gomock.Any(), r.tenant, "h").Return([]portdoc.ContentRef{content}, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, tender).Return(lifecycle.Tender{}, nil).Times(2)
			moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, tender, gomock.Any()).Return(authoring.FileNotice{}, assert.AnError)
			moves.EXPECT().LockFiles(gomock.Any(), r.tenant, tender, gomock.Any()).Return(nil)
			files.EXPECT().GetForUpdate(gomock.Any(), r.tenant, content.ID).Return(documents.Version{}, nil)
			files.EXPECT().Block(gomock.Any(), r.tenant, content.ID, gomock.Any()).Return(assert.AnError)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t)
			set(r)
			err := r.s.spread(context.Background(), r.tenant, "h", documents.ScanVerdict{State: documents.ScanInfected})
			assert.ErrorIs(t, err, assert.AnError)
		})
	}
}
