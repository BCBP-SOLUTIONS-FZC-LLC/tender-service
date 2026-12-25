package documents

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// linked is a handover with one link in the given state.
func (f *handoverFixture) linked(t *testing.T, state lifecycle.LinkState, tender *lifecycle.Tender) lifecycle.Handover {
	t.Helper()
	h := f.heldHandover(t, lifecycle.HandoverContent{Links: []lifecycle.MailLink{{URL: "https://files.example/a", Text: "files"}}})
	if tender != nil {
		h.State, h.TenderID = lifecycle.HandoverAttached, &tender.ID
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelEdit, true).Return(*tender, nil).AnyTimes()
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelView, false).Return(*tender, nil).AnyTimes()
		f.tenders.EXPECT().Lock(gomock.Any(), f.tenant, tender.ID).Return(*tender, nil).AnyTimes()
		f.tenders.EXPECT().Holders(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	}
	link := lifecycle.FileLink{HandoverID: h.ID, LinkNo: 1, State: state}
	f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil).AnyTimes()
	f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil).AnyTimes()
	f.link = link
	f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{h.ID}).DoAndReturn(
		func(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID][]lifecycle.FileLink, error) {
			return map[uuid.UUID][]lifecycle.FileLink{h.ID: {f.link}}, nil
		}).AnyTimes()
	f.store.EXPECT().LinkForUpdate(gomock.Any(), f.tenant, h.ID, 1).Return(link, nil).AnyTimes()
	return h
}

func linkFile(n byte, name string) documents.Recording {
	return documents.Recording{
		UploadID: uuid.UUID{15: n},
		Upload:   documents.Upload{Name: name, SizeBytes: 3, MediaType: "application/pdf", SHA256: strings.Repeat("b", 64)},
	}
}

func (f *handoverFixture) stagedUpload(it documents.Recording) {
	raw, _ := hex.DecodeString(it.Upload.SHA256)
	f.objects.EXPECT().Head(gomock.Any(), documents.StagingKey(f.tenant, it.UploadID)).
		Return(port.ObjectInfo{Size: it.Upload.SizeBytes, SHA256: base64.StdEncoding.EncodeToString(raw)}, nil)
}

// newThenStored answers a version as unrecorded, then as the one the recording inserted.
func (f *handoverFixture) newThenStored(id uuid.UUID) {
	f.docs.EXPECT().Get(gomock.Any(), f.tenant, id).Return(documents.Version{}, documents.ErrNotFound)
	f.docs.EXPECT().Get(gomock.Any(), f.tenant, id).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) { return f.inserted[0], nil })
}

func TestLinkUploadURLs(t *testing.T) {
	ctx := context.Background()

	t.Run("a held handover names no duplicate", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		h := f.linked(t, lifecycle.LinkNeedsDownload, nil)
		f.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(3), presignTTL).Return(port.PresignedPut{URL: "u"}, nil)
		slots, err := f.svc.LinkUploadURLs(ctx, f.person(), h.ID, 1, []documents.Recording{linkFile(1, "a.pdf")})
		require.NoError(t, err)
		require.Len(t, slots, 1)
		assert.Nil(t, slots[0].DuplicateOfID)
	})

	t.Run("a file over its kind's bound", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		h := f.linked(t, lifecycle.LinkNeedsDownload, nil)
		big := linkFile(1, "a.pdf")
		big.Upload.SizeBytes = 1<<20 + 1
		_, err := f.svc.LinkUploadURLs(ctx, f.person(), h.ID, 1, []documents.Recording{big})
		assert.Equal(t, errcode.UploadTooLarge, codeFrom(t, err))
	})

	for name, tc := range map[string]struct {
		state lifecycle.LinkState
		link  int
		code  errcode.Code
	}{
		"a fetched link":       {lifecycle.LinkFetched, 1, errcode.HandoverLinkStateInvalid},
		"a link not needed":    {lifecycle.LinkNotNeeded, 1, errcode.HandoverLinkStateInvalid},
		"a number with no row": {lifecycle.LinkNeedsDownload, 2, errcode.HandoverLinkNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			h := f.linked(t, tc.state, nil)
			_, err := f.svc.LinkUploadURLs(ctx, f.person(), h.ID, tc.link, []documents.Recording{linkFile(1, "a.pdf")})
			assert.Equal(t, tc.code, codeFrom(t, err))
		})
	}

	t.Run("a rejected handover, and a filed one of a closed or hidden Tender", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		rejected := f.heldHandover(t, lifecycle.HandoverContent{})
		rejected.State = lifecycle.HandoverRejected
		f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, rejected.ID).Return(rejected, nil)
		_, err := f.svc.LinkUploadURLs(ctx, f.person(), rejected.ID, 1, nil)
		assert.Equal(t, errcode.HandoverRejected, codeFrom(t, err))

		closed := f.linked(t, lifecycle.LinkNeedsDownload, &lifecycle.Tender{ID: uuid.New(), State: lifecycle.StateLost})
		_, err = f.svc.LinkUploadURLs(ctx, f.person(), closed.ID, 1, nil)
		assert.Equal(t, errcode.TenderClosed, codeFrom(t, err))

		hidden := f.heldHandover(t, lifecycle.HandoverContent{})
		tender := uuid.New()
		hidden.State, hidden.TenderID = lifecycle.HandoverNewTender, &tender
		f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, hidden.ID).Return(hidden, nil)
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).
			Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		_, err = f.svc.LinkUploadURLs(ctx, f.person(), hidden.ID, 1, nil)
		assert.Equal(t, errcode.HandoverNotFound, codeFrom(t, err))
	})
}

func TestRecordLinkFiles(t *testing.T) {
	ctx := context.Background()

	t.Run("on a held handover the versions have no Tender and the link turns uploaded", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		h := f.linked(t, lifecycle.LinkNeedsDownload, nil)
		it := linkFile(1, "a.zip")
		it.Archive = true
		f.stagedUpload(it)
		f.newThenStored(it.UploadID)
		f.storesVersions()
		f.versions.EXPECT().CountLinkUploads(gomock.Any(), f.tenant, h.ID).Return(1, nil)
		f.store.EXPECT().MoveLink(gomock.Any(), f.tenant, h.ID, 1, lifecycle.LinkUploaded, gomock.Any()).
			DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID, int, lifecycle.LinkState, uuid.UUID) (lifecycle.FileLink, error) {
				f.link.State = lifecycle.LinkUploaded
				return f.link, nil
			})
		who := f.person()

		got, _, err := f.svc.RecordLinkFiles(ctx, who, key, h.ID, 1, []documents.Recording{it})
		require.NoError(t, err)
		require.Len(t, got.Versions, 1)
		v := f.inserted[0]
		assert.Nil(t, v.TenderID)
		assert.Equal(t, documents.SourceMailLink, v.Source)
		assert.Equal(t, 1, *v.MailLinkNo)
		assert.Equal(t, who.UserID, *v.UploadedBy)
		require.NotNil(t, v.ArchiveExpansion)
		assert.Equal(t, lifecycle.LinkUploaded, got.Link.State)
		assert.Equal(t, "https://files.example/a", *got.Link.URL)
		assert.Equal(t, []string{lifecycle.EntryHandoverLinkMarked}, f.entryTypes())
	})

	t.Run("on a filed handover each file is a document of the Tender", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		tender := lifecycle.Tender{ID: uuid.New(), TenantID: f.tenant, State: lifecycle.StateReceived}
		h := f.linked(t, lifecycle.LinkUploaded, &tender)
		it := linkFile(1, "a.pdf")
		f.stagedUpload(it)
		f.newThenStored(it.UploadID)
		f.storesVersions()
		f.versions.EXPECT().CountLinkUploads(gomock.Any(), f.tenant, h.ID).Return(2, nil)

		got, _, err := f.svc.RecordLinkFiles(ctx, f.person(), key, h.ID, 1, []documents.Recording{it})
		require.NoError(t, err)
		assert.Equal(t, tender.ID, *got.Versions[0].TenderID)
		assert.Equal(t, []string{documents.EntryReceived, lifecycle.EntryHandoverLinkMarked}, f.entryTypes())
		assert.Equal(t, tender.ID, f.entries[1].ChainKey)
	})

	recorded := func(t *testing.T, stored documents.Version) (*handoverFixture, lifecycle.Handover, *error) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		h := f.linked(t, lifecycle.LinkUploaded, nil)
		it := linkFile(1, "a.pdf")
		f.stagedUpload(it)
		no := 1
		if stored.MailLinkNo == nil {
			stored.HandoverID, stored.MailLinkNo, stored.ContentHash = &h.ID, &no, it.Upload.SHA256
		}
		f.docs.EXPECT().Get(gomock.Any(), f.tenant, it.UploadID).Return(stored, nil).AnyTimes()
		f.versions.EXPECT().CountLinkUploads(gomock.Any(), f.tenant, h.ID).Return(1, nil).AnyTimes()
		_, _, err := f.svc.RecordLinkFiles(ctx, f.person(), key, h.ID, 1, []documents.Recording{it})
		return f, h, &err
	}

	t.Run("a repeated upload id records nothing", func(t *testing.T) {
		f, _, err := recorded(t, documents.Version{})
		require.NoError(t, *err)
		assert.Empty(t, f.entries)
	})
	t.Run("an upload id recorded for another link", func(t *testing.T) {
		other := 2
		_, _, err := recorded(t, documents.Version{MailLinkNo: &other})
		assert.Equal(t, errcode.UploadNotFound, codeFrom(t, *err))
	})

	t.Run("more than 100 files uploaded by hand", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		h := f.linked(t, lifecycle.LinkNeedsDownload, nil)
		it := linkFile(1, "a.pdf")
		f.stagedUpload(it)
		f.docs.EXPECT().Get(gomock.Any(), f.tenant, it.UploadID).Return(documents.Version{}, documents.ErrNotFound)
		f.storesVersions()
		f.versions.EXPECT().CountLinkUploads(gomock.Any(), f.tenant, h.ID).Return(101, nil)
		_, _, err := f.svc.RecordLinkFiles(ctx, f.person(), key, h.ID, 1, []documents.Recording{it})
		assert.Equal(t, errcode.HandoverTooLarge, codeFrom(t, err))
	})

	t.Run("a role outside the taxonomy", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		key := f.keyed(t)
		h := f.linked(t, lifecycle.LinkNeedsDownload, nil)
		it := linkFile(1, "a.pdf")
		role := "nonsense"
		it.Role = &role
		f.stagedUpload(it)
		_, _, err := f.svc.RecordLinkFiles(ctx, f.person(), key, h.ID, 1, []documents.Recording{it})
		assert.Equal(t, errcode.RoleNotInTaxonomy, codeFrom(t, err))
	})
}

func TestRecordLinkFilesRunsAgainWhenTheMailIsFiled(t *testing.T) {
	// A store that answers a filed mail at every lock and a held one at every read never settles, so the run is bounded.
	f := newHandoverFixture(t)
	f.admits()
	held := f.heldHandover(t, lifecycle.HandoverContent{})
	filed := held
	tender := uuid.New()
	filed.State, filed.TenderID = lifecycle.HandoverAttached, &tender
	it := linkFile(1, "a.pdf")
	raw, _ := hex.DecodeString(it.Upload.SHA256)
	f.objects.EXPECT().Head(gomock.Any(), gomock.Any()).
		Return(port.ObjectInfo{Size: it.Upload.SizeBytes, SHA256: base64.StdEncoding.EncodeToString(raw)}, nil).Times(refiledRuns)
	f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, held.ID).Return(held, nil).Times(refiledRuns)
	f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{held.ID}).Return(map[uuid.UUID][]lifecycle.FileLink{
		held.ID: {{HandoverID: held.ID, LinkNo: 1, State: lifecycle.LinkNeedsDownload}},
	}, nil).Times(refiledRuns)
	f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, held.ID).Return(filed, nil).Times(refiledRuns)

	_, _, err := f.svc.RecordLinkFiles(context.Background(), f.person(), f.keyed(t), held.ID, 1, []documents.Recording{it})

	require.ErrorIs(t, err, errRefiled)
}

func TestReplayedLinkRecordingAuthorizesAtViewLevel(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		load, links error
		linkNo      int
		code        errcode.Code
	}{
		"a hidden Tender":      {load: errcode.New(errcode.TenderNotFound, ""), linkNo: 1, code: errcode.HandoverNotFound},
		"a failed Tender read": {load: assert.AnError, linkNo: 1},
		"a failed link read":   {links: assert.AnError, linkNo: 1},
		"a number with no row": {linkNo: 2, code: errcode.HandoverLinkNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			h := f.heldHandover(t, lifecycle.HandoverContent{})
			tender := uuid.New()
			h.State, h.TenderID = lifecycle.HandoverAttached, &tender
			f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
			f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{}, tc.load)
			f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{h.ID}).
				Return(map[uuid.UUID][]lifecycle.FileLink{h.ID: {{HandoverID: h.ID, LinkNo: 1}}}, tc.links).AnyTimes()

			_, err := f.svc.linkRecorded(ctx, f.person(), h.ID, tc.linkNo, nil)

			if tc.code != (errcode.Code{}) {
				assert.Equal(t, tc.code, codeFrom(t, err))
				return
			}
			assert.ErrorIs(t, err, assert.AnError)
		})
	}
}

func TestLinkRoutesPassOnEveryFailure(t *testing.T) {
	// target answers the authorization reads of a link route on a handover filed under a Tender.
	target := func(f *handoverFixture, h lifecycle.Handover, tender lifecycle.Tender, link lifecycle.FileLink) []func(error) {
		f.tenders.EXPECT().Holders(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		return []func(error){
			func(err error) { f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, err) },
			func(err error) {
				f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelEdit, true).Return(tender, err).Times(1)
			},
			func(err error) {
				f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{h.ID}).
					Return(map[uuid.UUID][]lifecycle.FileLink{h.ID: {link}}, err)
			},
		}
	}
	lock := func(f *handoverFixture, h lifecycle.Handover, tender lifecycle.Tender, link lifecycle.FileLink) []func(error) {
		return []func(error){
			func(err error) { f.store.EXPECT().LockHandover(gomock.Any(), f.tenant, h.ID).Return(h, err) },
			func(err error) { f.tenders.EXPECT().Lock(gomock.Any(), f.tenant, tender.ID).Return(tender, err) },
			func(err error) { f.store.EXPECT().LinkForUpdate(gomock.Any(), f.tenant, h.ID, 1).Return(link, err) },
		}
	}
	filed := func(t *testing.T, f *handoverFixture) (lifecycle.Handover, lifecycle.Tender, lifecycle.FileLink) {
		tender := lifecycle.Tender{ID: uuid.New(), TenantID: f.tenant, State: lifecycle.StateReceived}
		h := f.heldHandover(t, lifecycle.HandoverContent{})
		h.State, h.TenderID = lifecycle.HandoverAttached, &tender.ID
		return h, tender, lifecycle.FileLink{HandoverID: h.ID, LinkNo: 1, State: lifecycle.LinkNeedsDownload}
	}

	t.Run("mark", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			h, tender, link := filed(t, f)
			f.keyed(t)
			steps := append(target(f, h, tender, link), lock(f, h, tender, link)...)
			steps = append(steps,
				func(err error) {
					f.store.EXPECT().MoveLink(gomock.Any(), f.tenant, h.ID, 1, lifecycle.LinkNotNeeded, gomock.Any()).Return(link, err)
				},
				func(err error) { f.appendErr = err })
			return steps, func() error {
				_, err := f.svc.MarkLink(context.Background(), f.person(), h.ID, 1, lifecycle.LinkNotNeeded)
				return err
			}
		})
	})

	t.Run("record", func(t *testing.T) {
		failEach(t, func(t *testing.T, f *handoverFixture) ([]func(error), func() error) {
			h, tender, link := filed(t, f)
			key := f.keyed(t)
			it := linkFile(1, "a.pdf")
			steps := target(f, h, tender, link)
			steps = append(steps,
				func(err error) {
					raw, _ := hex.DecodeString(it.Upload.SHA256)
					f.objects.EXPECT().Head(gomock.Any(), gomock.Any()).
						Return(port.ObjectInfo{Size: it.Upload.SizeBytes, SHA256: base64.StdEncoding.EncodeToString(raw)}, err)
				},
				func(err error) {
					f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelEdit, true).Return(tender, err).Times(1)
				})
			steps = append(steps, lock(f, h, tender, link)...)
			steps = append(steps,
				func(err error) {
					f.docs.EXPECT().Get(gomock.Any(), f.tenant, it.UploadID).Return(documents.Version{}, or(err, documents.ErrNotFound))
				},
				func(err error) {
					f.docs.EXPECT().LiveOriginal(gomock.Any(), f.tenant, tender.ID, gomock.Any()).
						Return(documents.Version{}, or(err, documents.ErrNotFound))
				},
				func(err error) {
					f.docs.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, v documents.Version) (documents.Version, bool, error) { return v, true, err })
				},
				func(err error) { f.appendErr = err },
				func(err error) { f.versions.EXPECT().CountLinkUploads(gomock.Any(), f.tenant, h.ID).Return(1, err) },
				func(err error) {
					f.store.EXPECT().MoveLink(gomock.Any(), f.tenant, h.ID, 1, lifecycle.LinkUploaded, gomock.Any()).Return(link, err)
				})
			return steps, func() error {
				_, _, err := f.svc.RecordLinkFiles(context.Background(), f.person(), key, h.ID, 1, []documents.Recording{it})
				return err
			}
		})
	})
}

func TestMarkLink(t *testing.T) {
	ctx := context.Background()

	for name, tc := range map[string]struct {
		from, to lifecycle.LinkState
		moves    bool
		code     errcode.Code
	}{
		"not needed":       {lifecycle.LinkNeedsDownload, lifecycle.LinkNotNeeded, true, errcode.Code{}},
		"the mark undone":  {lifecycle.LinkNotNeeded, lifecycle.LinkNeedsDownload, true, errcode.Code{}},
		"already marked":   {lifecycle.LinkNotNeeded, lifecycle.LinkNotNeeded, false, errcode.Code{}},
		"a fetched link":   {lifecycle.LinkFetched, lifecycle.LinkNotNeeded, false, errcode.HandoverLinkStateInvalid},
		"an uploaded link": {lifecycle.LinkUploaded, lifecycle.LinkNeedsDownload, false, errcode.HandoverLinkStateInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			f.keyed(t)
			h := f.linked(t, tc.from, nil)
			if tc.moves {
				f.store.EXPECT().MoveLink(gomock.Any(), f.tenant, h.ID, 1, tc.to, gomock.Any()).
					Return(lifecycle.FileLink{HandoverID: h.ID, LinkNo: 1, State: tc.to}, nil)
			}
			got, err := f.svc.MarkLink(ctx, f.person(), h.ID, 1, tc.to)
			if tc.code != (errcode.Code{}) {
				assert.Equal(t, tc.code, codeFrom(t, err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.to, got.State)
			assert.Equal(t, "files", *got.Text)
			assert.Len(t, f.entries, map[bool]int{true: 1}[tc.moves])
		})
	}
}
