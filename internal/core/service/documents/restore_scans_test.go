package documents

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

type restoreScanRig struct {
	*fileRig
	docs, content *docmocks.MockScanRestoreStore
	copies        *docmocks.MockSealedCopies
	objects       *mocks.MockObjectStore
	job           *RestoreScans
}

func newRestoreScanRig(t *testing.T) *restoreScanRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &restoreScanRig{fileRig: newFileRig(t), docs: docmocks.NewMockScanRestoreStore(ctrl), content: docmocks.NewMockScanRestoreStore(ctrl),
		copies: docmocks.NewMockSealedCopies(ctrl), objects: mocks.NewMockObjectStore(ctrl)}
	r.job = NewRestoreScans(r.s, r.docs, r.content, r.copies, r.objects)
	return r
}

// pending is a pending version. A document's object is named after its row, a Deliverable file's after its upload.
func (r *restoreScanRig) pending(tender *uuid.UUID, file bool) documents.Version {
	id := uuid.New()
	name := id
	if file {
		name = uuid.New()
	}
	return documents.Version{ID: id, TenantID: r.tenant, TenderID: tender, DocumentID: uuid.New(), File: file,
		ObjectKey: "tenants/" + r.tenant.String() + "/" + name.String(), ContentHash: "h", SizeBytes: 7,
		ScanState: documents.ScanPending, IngestState: documents.IngestReceived}
}

// boundTo is the row the object's key is bound to: a document's naming row, and the file version the job claimed.
func boundTo(v documents.Version) uuid.UUID {
	if v.File {
		return v.ID
	}
	return v.KeyRowID()
}

func (r *restoreScanRig) pages(docs, content []documents.Version) {
	r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return(docs, nil)
	r.content.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return(content, nil)
}

func (r *restoreScanRig) staged(v documents.Version, err error) {
	r.objects.EXPECT().Head(gomock.Any(), documents.StagingKey(r.tenant, v.KeyRowID())).Return(port.ObjectInfo{}, err)
}

func (r *restoreScanRig) final(v documents.Version, info port.ObjectInfo, err error) {
	r.objects.EXPECT().Head(gomock.Any(), v.ObjectKey).Return(info, err)
}

func proven(v documents.Version) port.ObjectInfo {
	return port.ObjectInfo{Size: envelope.SealedSize(v.SizeBytes), VersionID: "ov", Metadata: map[string]string{
		envelope.MetaWrappedKey: "vault:v2:k", envelope.MetaKeyVersion: "2",
		envelope.MetaBoundVersion: boundTo(v).String(), envelope.MetaContentHash: v.ContentHash,
	}}
}

func stored(v documents.Version) portdoc.StoredObject {
	return portdoc.StoredObject{VersionID: "ov", WrappedKey: "vault:v2:k", KeyVersion: 2, BoundVersion: boundTo(v)}
}

func (r *restoreScanRig) run(t *testing.T) portlc.ScanRecovery {
	t.Helper()
	got, err := r.job.RecoverScans(context.Background(), r.tenant)
	require.NoError(t, err)
	return got
}

// §20.6 row Scan states.
func TestRestoreScansAsksAgainForAFileWhoseStagedBytesExist(t *testing.T) {
	r := newRestoreScanRig(t)
	doc, file := r.pending(&r.tender, false), r.pending(&r.tender, true)
	sharer := doc
	sharer.ID = uuid.New()
	r.pages([]documents.Version{doc, sharer}, []documents.Version{file})
	r.staged(doc, nil)
	r.staged(file, nil)
	r.docs.EXPECT().ReaskScan(gomock.Any(), r.tenant, doc.ObjectKey).Return(nil)
	r.content.EXPECT().ReaskScan(gomock.Any(), r.tenant, file.ObjectKey).Return(nil)
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, nil)

	assert.Equal(t, portlc.ScanRecovery{Asked: 2}, r.run(t), "one request a stored file, and nothing is listed")
}

func TestRestoreScansSetsCleanOnlyWhatItsObjectProves(t *testing.T) {
	r := newRestoreScanRig(t)
	doc := r.pending(&r.tender, false)
	r.pages([]documents.Version{doc}, nil)
	r.staged(doc, port.ErrObjectMissing)
	r.final(doc, proven(doc), nil)
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(lifecycle.Tender{ID: r.tender}, nil)
	clean := doc
	clean.ScanState = documents.ScanClean
	r.docs.EXPECT().RestoreEncrypted(gomock.Any(), r.tenant, doc.ObjectKey, stored(doc)).Return([]documents.Version{clean}, nil)
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, nil)

	assert.Equal(t, portlc.ScanRecovery{Restored: 1}, r.run(t))
	require.Len(t, r.events, 1, "the file is announced as the encryption job announces it")
	assert.Equal(t, documents.EventDocumentVersionReceived, r.events[0].Type)
}

func TestRestoreScansMovesTheSectionOfARestoredDeliverableFile(t *testing.T) {
	r := newRestoreScanRig(t)
	file := r.pending(&r.tender, true)
	notice := authoring.FileNotice{Users: map[uuid.UUID][]uuid.UUID{file.ID: {uuid.New()}}}
	r.pages(nil, []documents.Version{file})
	r.staged(file, port.ErrObjectMissing)
	r.final(file, proven(file), nil)
	r.locked(file, []documents.Version{file})
	r.moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{file.ID}).Return(notice, nil)
	r.content.EXPECT().RestoreEncrypted(gomock.Any(), r.tenant, file.ObjectKey, stored(file)).Return([]documents.Version{file}, nil)
	r.moves.EXPECT().FilesCleared(gomock.Any(), r.tenant, r.tender, []uuid.UUID{file.ID}, notice).Return(nil)
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, nil)

	assert.Equal(t, portlc.ScanRecovery{Restored: 1}, r.run(t))
}

func TestRestoreScansLeavesAFileWhoseObjectIsBoundToNoVersionSharingIt(t *testing.T) {
	r := newRestoreScanRig(t)
	file := r.pending(&r.tender, true)
	info := proven(file)
	info.Metadata[envelope.MetaBoundVersion] = uuid.NewString()
	r.pages(nil, []documents.Version{file})
	r.staged(file, port.ErrObjectMissing)
	r.final(file, info, nil)
	r.locked(file, []documents.Version{file})
	r.moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{file.ID}).Return(authoring.FileNotice{}, nil)
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, nil)

	assert.Equal(t, portlc.ScanRecovery{Unproven: 1,
		Listed: []portlc.UnrecreatedObject{{Key: file.ObjectKey, Reason: "object_unproven"}}}, r.run(t))
}

func TestRestoreScansListsAndLeavesAnObjectThatProvesTooLittle(t *testing.T) {
	for name, change := range map[string]func(info *port.ObjectInfo){
		"no bound version":      func(i *port.ObjectInfo) { delete(i.Metadata, envelope.MetaBoundVersion) },
		"another row's binding": func(i *port.ObjectInfo) { i.Metadata[envelope.MetaBoundVersion] = uuid.NewString() },
		"another hash":          func(i *port.ObjectInfo) { i.Metadata[envelope.MetaContentHash] = "other" },
		"a short object":        func(i *port.ObjectInfo) { i.Size-- },
		"no storage version":    func(i *port.ObjectInfo) { i.VersionID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreScanRig(t)
			doc := r.pending(&r.tender, false)
			info := proven(doc)
			change(&info)
			r.pages([]documents.Version{doc}, nil)
			r.staged(doc, port.ErrObjectMissing)
			r.final(doc, info, nil)
			r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, nil)

			assert.Equal(t, portlc.ScanRecovery{Unproven: 1,
				Listed: []portlc.UnrecreatedObject{{Key: doc.ObjectKey, Reason: "object_unproven"}}}, r.run(t))
		})
	}
}

// With neither object the version is quarantined as the scan job does, under the restore's own actor.
func TestRestoreScansQuarantinesAFileWithNeitherObject(t *testing.T) {
	r := newRestoreScanRig(t)
	doc := r.pending(nil, false)
	r.pages([]documents.Version{doc}, nil)
	r.staged(doc, port.ErrObjectMissing)
	r.final(doc, port.ObjectInfo{}, port.ErrObjectMissing)
	r.docs.EXPECT().ReaskScan(gomock.Any(), r.tenant, doc.ObjectKey).Return(nil)
	r.store.EXPECT().Get(gomock.Any(), r.tenant, doc.ID).Return(doc, nil).Times(2)
	r.store.EXPECT().GetForUpdate(gomock.Any(), r.tenant, doc.ID).Return(doc, nil)
	r.store.EXPECT().LockPendingSharers(gomock.Any(), r.tenant, doc.ObjectKey).Return([]documents.Version{doc}, nil)
	blocked := doc
	blocked.IngestState = documents.IngestQuarantined
	r.store.EXPECT().BlockVersion(gomock.Any(), r.tenant, doc.ID,
		portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonObjectMissing}).Return(blocked, nil)
	r.store.EXPECT().Uploader(gomock.Any(), r.tenant, r.tenant, doc.ID).Return(nil, nil)
	var actors []evidence.Actor
	ledger := mocks.NewMockEvidenceLog(gomock.NewController(t))
	ledger.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		actors = append(actors, d.Actor)
		return evidence.Entry{}, nil
	})
	r.s.evidence = ledger
	r.job = NewRestoreScans(r.s, r.docs, r.content, r.copies, r.objects)
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return([]string{"sealed/a"}, nil)

	assert.Equal(t, portlc.ScanRecovery{Missing: 1,
		Listed:  []portlc.UnrecreatedObject{{Key: doc.ObjectKey, Reason: documents.ReasonObjectMissing}},
		Blocked: 1, BlockedList: []portlc.UnrecreatedObject{{Key: "sealed/a", Reason: "blocked_file_under_object_lock"}},
	}, r.run(t))
	assert.Equal(t, []evidence.Actor{evidence.JobActor("restore_reconciliation")}, actors)
}

func TestRestoreScansReadsEveryPageAndBoundsWhatItLists(t *testing.T) {
	r := newRestoreScanRig(t)
	var first []documents.Version
	for range restorePage {
		first = append(first, r.pending(&r.tender, false))
	}
	r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, restorePage).Return(first, nil)
	r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, first[restorePage-1].ID, restorePage).Return(nil, nil)
	r.content.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, restorePage).Return(nil, nil)
	// No staged object, and a final object that proves nothing.
	r.objects.EXPECT().Head(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, key string) (port.ObjectInfo, error) {
		if strings.HasPrefix(key, "staging/") {
			return port.ObjectInfo{}, port.ErrObjectMissing
		}
		return port.ObjectInfo{VersionID: "ov"}, nil
	}).Times(2 * restorePage)
	var sealed []string
	for range restoreListed + 1 {
		sealed = append(sealed, uuid.NewString())
	}
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(sealed, nil)

	got := r.run(t)
	assert.Equal(t, restorePage, got.Unproven)
	assert.Len(t, got.Listed, restoreListed)
	assert.Equal(t, restoreListed+1, got.Blocked)
	assert.Len(t, got.BlockedList, restoreListed)
}

func TestRestoreScansFailsTheTenantOnAReadOrWriteThatFails(t *testing.T) {
	down := assert.AnError
	for name, set := range map[string]func(r *restoreScanRig, doc, file documents.Version){
		"the page": func(r *restoreScanRig, _, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return(nil, down)
		},
		"the staged object": func(r *restoreScanRig, doc, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{doc}, nil)
			r.staged(doc, down)
		},
		"the final object": func(r *restoreScanRig, doc, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{doc}, nil)
			r.staged(doc, port.ErrObjectMissing)
			r.final(doc, port.ObjectInfo{}, down)
		},
		"the reask of a missing file": func(r *restoreScanRig, doc, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{doc}, nil)
			r.staged(doc, port.ErrObjectMissing)
			r.final(doc, port.ObjectInfo{}, port.ErrObjectMissing)
			r.docs.EXPECT().ReaskScan(gomock.Any(), r.tenant, doc.ObjectKey).Return(down)
		},
		"the quarantine": func(r *restoreScanRig, doc, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{doc}, nil)
			r.staged(doc, port.ErrObjectMissing)
			r.final(doc, port.ObjectInfo{}, port.ErrObjectMissing)
			r.docs.EXPECT().ReaskScan(gomock.Any(), r.tenant, doc.ObjectKey).Return(nil)
			r.store.EXPECT().Get(gomock.Any(), r.tenant, doc.ID).Return(documents.Version{}, down)
		},
		"the Tender lock of a document": func(r *restoreScanRig, doc, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{doc}, nil)
			r.staged(doc, port.ErrObjectMissing)
			r.final(doc, proven(doc), nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(lifecycle.Tender{}, down)
		},
		"the restore of a document": func(r *restoreScanRig, doc, _ documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{doc}, nil)
			r.staged(doc, port.ErrObjectMissing)
			r.final(doc, proven(doc), nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(lifecycle.Tender{}, nil)
			r.docs.EXPECT().RestoreEncrypted(gomock.Any(), r.tenant, doc.ObjectKey, stored(doc)).Return(nil, down)
		},
		"the restore of a file": func(r *restoreScanRig, _, file documents.Version) {
			r.docs.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return(nil, nil)
			r.content.EXPECT().PendingScans(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]documents.Version{file}, nil)
			r.staged(file, port.ErrObjectMissing)
			r.final(file, proven(file), nil)
			r.moves.EXPECT().PrepareFiles(gomock.Any(), r.tenant, r.tender, []uuid.UUID{file.ID}).Return(authoring.FileNotice{}, nil)
			r.locked(file, []documents.Version{file})
			r.content.EXPECT().RestoreEncrypted(gomock.Any(), r.tenant, file.ObjectKey, stored(file)).Return(nil, down)
		},
		"the blocked copies": func(r *restoreScanRig, _, _ documents.Version) {
			r.pages(nil, nil)
			r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, down)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreScanRig(t)
			set(r, r.pending(&r.tender, false), r.pending(&r.tender, true))

			_, err := r.job.RecoverScans(context.Background(), r.tenant)

			assert.ErrorIs(t, err, down)
		})
	}
}

// A file that moved on between the page and the locks, such as one another sharer's restore took, is left.
func TestRestoreScansLeavesAFileThatIsNoLongerPending(t *testing.T) {
	r := newRestoreScanRig(t)
	doc, file := r.pending(nil, false), r.pending(&r.tender, true)
	r.pages([]documents.Version{doc}, []documents.Version{file})
	r.staged(doc, port.ErrObjectMissing)
	r.final(doc, proven(doc), nil)
	r.docs.EXPECT().RestoreEncrypted(gomock.Any(), r.tenant, doc.ObjectKey, stored(doc)).Return(nil, nil)
	r.staged(file, port.ErrObjectMissing)
	r.final(file, proven(file), nil)
	r.files.EXPECT().Get(gomock.Any(), r.tenant, file.ID).Return(documents.Version{}, documents.ErrNotFound).AnyTimes()
	r.copies.EXPECT().BlockedSealedCopies(gomock.Any(), r.tenant).Return(nil, nil)

	assert.Equal(t, portlc.ScanRecovery{}, r.run(t))
	assert.Empty(t, r.events)
}
