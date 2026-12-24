package documents

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// handoverFixture answers every read a handover use case makes and records what it wrote.
type handoverFixture struct {
	svc      *Handovers
	store    *lifecyclemocks.MockHandoverStore
	versions *documentsmocks.MockHandoverVersions
	docs     *documentsmocks.MockStore
	intake   *lifecyclemocks.MockTenderIntake
	matcher  *documentsmocks.MockClientMatcher
	tenders  *lifecyclemocks.MockTenderAccess
	objects  *mocks.MockObjectStore
	crypto   *mocks.MockEncrypter
	tenant   uuid.UUID
	bd       uuid.UUID

	appendErr, enqueueErr error

	link     lifecycle.FileLink
	entries  []evidence.Draft
	events   []port.Event
	inserted []documents.Version
}

func newHandoverFixture(t *testing.T) *handoverFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &handoverFixture{
		store: lifecyclemocks.NewMockHandoverStore(ctrl), versions: documentsmocks.NewMockHandoverVersions(ctrl),
		docs: documentsmocks.NewMockStore(ctrl), intake: lifecyclemocks.NewMockTenderIntake(ctrl),
		matcher: documentsmocks.NewMockClientMatcher(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		objects: mocks.NewMockObjectStore(ctrl), tenant: uuid.New(), bd: uuid.New(),
	}
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), f.tenant).Return(profile.Profile{}, nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if f.appendErr != nil {
			return evidence.Entry{}, f.appendErr
		}
		f.entries = append(f.entries, d)
		return evidence.Entry{Draft: d, Seq: int64(len(f.entries))}, nil
	}).AnyTimes()
	out := mocks.NewMockOutbox(ctrl)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		f.events = append(f.events, evs...)
		return f.enqueueErr
	}).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	f.crypto = crypto
	crypto.EXPECT().Encrypt(gomock.Any(), f.tenant, "handover", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
			return "sealed:" + string(plain), nil
		}).AnyTimes()
	crypto.EXPECT().Decrypt(gomock.Any(), f.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			out := make([][]byte, len(items))
			for i, it := range items {
				out[i] = []byte(strings.TrimPrefix(it.Ciphertext, "sealed:"))
			}
			return out, nil
		}).AnyTimes()
	docs := New(Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 21}, f.tenders, f.docs, f.objects, profiles, log, out,
		write.NewRunner(tx, mocks.NewMockIdempotencyStore(ctrl)))
	f.svc = NewHandovers(docs, f.store, f.versions, f.intake, f.matcher, crypto)
	return f
}

func (f *handoverFixture) system() identity.Identity {
	return identity.Identity{TenantID: f.tenant, System: true, RequestID: "req"}
}

func (f *handoverFixture) delivery(names ...string) Delivery {
	sender := "buyer@client.example"
	d := Delivery{
		MessageRef: "msg-1", ReceivedAt: time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC), Sender: &sender,
		SenderCheck: lifecycle.SenderPassed, Subject: "New enquiry", MessageText: "Please price the bridge.",
		MailKind: lifecycle.MailNewEnquiry, MailKindSource: "rule",
	}
	for i, n := range names {
		d.Attachments = append(d.Attachments, DeliveredFile{
			UploadID: uuid.MustParse("00000000-0000-7000-8000-00000000000" + string(rune('1'+i))), Name: n,
			MediaType: "application/pdf", SizeBytes: 3, SHA256: strings.Repeat("a", 64),
		})
	}
	return d
}

// staged answers the head of each attachment's staging object with its declared size and hash.
func (f *handoverFixture) staged(d Delivery) {
	for _, a := range d.Attachments {
		raw, _ := hex.DecodeString(a.SHA256)
		f.objects.EXPECT().Head(gomock.Any(), documents.StagingKey(f.tenant, a.UploadID)).
			Return(port.ObjectInfo{Size: a.SizeBytes, SHA256: base64.StdEncoding.EncodeToString(raw)}, nil)
	}
}

func (f *handoverFixture) unrecorded(ref string) {
	f.store.EXPECT().ByMessageRef(gomock.Any(), f.tenant, ref).Return(lifecycle.Handover{}, lifecycle.ErrNotFound)
	f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, nil)
	f.store.EXPECT().ThreadMatches(gomock.Any(), f.tenant, gomock.Any()).Return(nil, nil)
	f.store.EXPECT().ReferenceCandidates(gomock.Any(), f.tenant).Return(nil, nil)
}

func (f *handoverFixture) storesHandover(inserted bool) *lifecycle.Handover {
	got := &lifecycle.Handover{}
	f.store.EXPECT().InsertHandover(gomock.Any(), gomock.Any(), 14).DoAndReturn(
		func(_ context.Context, h lifecycle.Handover, _ int) (lifecycle.Handover, bool, error) {
			*got = h
			return h, inserted, nil
		})
	return got
}

func (f *handoverFixture) storesVersions() {
	f.docs.EXPECT().LiveOriginal(gomock.Any(), f.tenant, gomock.Any(), gomock.Any()).
		Return(documents.Version{}, documents.ErrNotFound).AnyTimes()
	f.docs.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
			f.inserted = append(f.inserted, v)
			return v, true, nil
		}).AnyTimes()
}

func (f *handoverFixture) entryTypes() []string {
	var out []string
	for _, e := range f.entries {
		out = append(out, e.EntryType)
	}
	return out
}

func (f *handoverFixture) eventTypes() []string {
	var out []string
	for _, e := range f.events {
		out = append(out, e.Type)
	}
	return out
}

// failEach runs a use case once per step, failing that step after the earlier ones answered. Each step registers one
// expectation and answers the error it is given.
func failEach(t *testing.T, setup func(t *testing.T, f *handoverFixture) ([]func(error), func() error)) {
	t.Helper()
	probe := newHandoverFixture(t)
	steps, _ := setup(t, probe)
	for i := range steps {
		t.Run("step "+strconv.Itoa(i+1)+" fails", func(t *testing.T) {
			f := newHandoverFixture(t)
			f.admits()
			steps, run := setup(t, f)
			for _, step := range steps[:i] {
				step(nil)
			}
			steps[i](assert.AnError)
			assert.ErrorIs(t, run(), assert.AnError)
		})
	}
}

// or answers the step's error, or else the value's own.
func or(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

func TestDeliverPassesOnEveryFailure(t *testing.T) {
	common := func(f *handoverFixture, d Delivery) []func(error) {
		return []func(error){
			func(err error) {
				f.store.EXPECT().ByMessageRef(gomock.Any(), f.tenant, d.MessageRef).Return(lifecycle.Handover{}, or(err, lifecycle.ErrNotFound))
			},
			func(err error) {
				raw, _ := hex.DecodeString(d.Attachments[0].SHA256)
				f.objects.EXPECT().Head(gomock.Any(), gomock.Any()).
					Return(port.ObjectInfo{Size: d.Attachments[0].SizeBytes, SHA256: base64.StdEncoding.EncodeToString(raw)}, err)
			},
			func(err error) { f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, err) },
			func(err error) { f.store.EXPECT().ThreadMatches(gomock.Any(), f.tenant, gomock.Any()).Return(nil, err) },
			func(err error) { f.store.EXPECT().ReferenceCandidates(gomock.Any(), f.tenant).Return(nil, err) },
		}
	}
	insert := func(f *handoverFixture) []func(error) {
		return []func(error){
			func(err error) {
				f.store.EXPECT().InsertHandover(gomock.Any(), gomock.Any(), 14).DoAndReturn(
					func(_ context.Context, h lifecycle.Handover, _ int) (lifecycle.Handover, bool, error) {
						return h, true, err
					})
			},
			func(err error) { f.store.EXPECT().InsertLink(gomock.Any(), f.tenant, gomock.Any()).Return(err) },
		}
	}
	linked := func(f *handoverFixture) Delivery {
		d := f.delivery("scope.pdf")
		d.Links = []DeliveredLink{{URL: "https://files.example/a", Text: "tender", Result: "needs_download", Reason: "no_access"}}
		return d
	}
	run := func(f *handoverFixture, d Delivery) func() error {
		return func() error {
			_, err := f.svc.Deliver(context.Background(), f.system(), d)
			return err
		}
	}

	t.Run("a held mail", func(t *testing.T) {
		failEach(t, func(_ *testing.T, f *handoverFixture) ([]func(error), func() error) {
			d := linked(f)
			f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, gomock.Any()).Return(nil, nil).AnyTimes()
			f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return([]uuid.UUID{f.bd}).AnyTimes()
			steps := append(common(f, d), insert(f)...)
			steps = append(steps,
				func(err error) {
					f.docs.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(documents.Version{}, true, err)
				},
				func(err error) { f.appendErr = err },
				func(err error) { f.enqueueErr = err })
			return steps, run(f, d)
		})
	})

	t.Run("the mail of a known contact", func(t *testing.T) {
		failEach(t, func(_ *testing.T, f *handoverFixture) ([]func(error), func() error) {
			d := linked(f)
			client, tender := uuid.New(), uuid.New()
			f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, gomock.Any()).Return([]uuid.UUID{client}, nil).AnyTimes()
			f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return([]uuid.UUID{f.bd}).AnyTimes()
			steps := append(common(f, d),
				func(err error) {
					f.intake.EXPECT().CheckClient(gomock.Any(), f.tenant, &client).Return(portlc.Client{ID: client}, err)
				},
				func(err error) {
					f.intake.EXPECT().RecordReceived(gomock.Any(), gomock.Any()).
						Return(lifecycle.Tender{ID: tender, TenantID: f.tenant, State: lifecycle.StateReceived}, int64(1), err)
				})
			steps = append(steps, insert(f)...)
			steps = append(steps,
				func(err error) { f.appendErr = err },
				func(err error) {
					f.docs.EXPECT().LiveOriginal(gomock.Any(), f.tenant, tender, gomock.Any()).
						Return(documents.Version{}, or(err, documents.ErrNotFound))
				},
				func(err error) {
					f.docs.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, v documents.Version) (documents.Version, bool, error) { return v, true, err })
				},
				func(err error) { f.enqueueErr = err })
			return steps, run(f, d)
		})
	})
}

func TestDeliverHoldsMailOfAnUnknownSender(t *testing.T) {
	f := newHandoverFixture(t)
	d := f.delivery("scope.pdf", "drawings.zip")
	d.Attachments[0], d.Attachments[1] = d.Attachments[1], d.Attachments[0]
	d.Links = []DeliveredLink{{URL: "https://files.example/a", Text: "tender", Result: "needs_download", Reason: "no_access"}}
	f.unrecorded(d.MessageRef)
	f.staged(d)
	f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, *d.Sender).Return(nil, nil)
	stored := f.storesHandover(true)
	f.store.EXPECT().InsertLink(gomock.Any(), f.tenant, gomock.Any()).Return(nil)
	f.storesVersions()
	f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return([]uuid.UUID{f.bd})

	got, err := f.svc.Deliver(context.Background(), f.system(), d)
	require.NoError(t, err)
	assert.False(t, got.Duplicate)
	assert.Equal(t, lifecycle.HandoverHeld, got.Handover.State)
	assert.Equal(t, []lifecycle.HoldReason{lifecycle.HoldSenderUnknown}, stored.HoldReasons)
	assert.Contains(t, *stored.Protected, "Please price the bridge.")

	require.Len(t, f.inserted, 2, "in the order of their ids")
	assert.Equal(t, "scope.pdf", *f.inserted[0].Name)
	assert.Nil(t, f.inserted[0].TenderID)
	assert.Equal(t, stored.ID, *f.inserted[0].HandoverID)
	assert.Equal(t, documents.SourceMailAttachment, f.inserted[0].Source)
	assert.Equal(t, documents.HandoverObjectKey(f.tenant, stored.ID, f.inserted[0].ID), f.inserted[0].ObjectKey)
	require.NotNil(t, f.inserted[1].ArchiveExpansion, "a .zip attachment is an archive")

	assert.Equal(t, []string{lifecycle.EntryHandoverReceived}, f.entryTypes())
	assert.Equal(t, f.tenant, f.entries[0].ChainKey)
	require.Equal(t, []string{lifecycle.EventMailLinksPending}, f.eventTypes())
	payload := f.events[0].Payload.(map[string]any)
	assert.Equal(t, 1, payload["link_count"])
	assert.Equal(t, int64(1), payload["chain_seq"])
	assert.NotContains(t, payload, "tender_id")
	assert.Equal(t, stored.ID, f.events[0].OrderingKey)
}

func TestDeliverHoldsMailThatMatchesATender(t *testing.T) {
	f := newHandoverFixture(t)
	d := f.delivery()
	d.ThreadRefs = []string{"<a@x>"}
	tender := uuid.New()
	f.store.EXPECT().ByMessageRef(gomock.Any(), f.tenant, d.MessageRef).Return(lifecycle.Handover{}, lifecycle.ErrNotFound)
	f.store.EXPECT().HoldDays(gomock.Any(), f.tenant).Return(14, nil)
	f.store.EXPECT().ThreadMatches(gomock.Any(), f.tenant, d.ThreadRefs).Return([]lifecycle.MatchCandidate{{TenderID: tender}}, nil)
	f.store.EXPECT().ReferenceCandidates(gomock.Any(), f.tenant).Return(nil, nil)
	stored := f.storesHandover(true)

	got, err := f.svc.Deliver(context.Background(), f.system(), d)
	require.NoError(t, err)
	assert.Equal(t, tender, *got.Handover.MatchedTenderID)
	assert.Equal(t, []lifecycle.HoldReason{lifecycle.HoldMatchesTender}, stored.HoldReasons)
	assert.Equal(t, tender, f.entries[0].ChainKey)
	assert.Empty(t, f.events)
}

func TestDeliverFilesMailOfAKnownContactAsANewTender(t *testing.T) {
	f := newHandoverFixture(t)
	d := f.delivery("scope.pdf")
	d.Subject = strings.Repeat("s", 301)
	client, tender := uuid.New(), uuid.New()
	f.unrecorded(d.MessageRef)
	f.staged(d)
	f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, *d.Sender).Return([]uuid.UUID{client}, nil)
	sector := "marine"
	f.intake.EXPECT().CheckClient(gomock.Any(), f.tenant, &client).Return(portlc.Client{ID: client, Sector: &sector}, nil)
	f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return([]uuid.UUID{f.bd})
	f.intake.EXPECT().RecordReceived(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, r portlc.ReceivedTender) (lifecycle.Tender, int64, error) {
			assert.Equal(t, strings.Repeat("s", 300), r.Input.Title)
			assert.Equal(t, client, *r.Input.ClientID)
			assert.Equal(t, "marine", *r.Input.Sector)
			assert.Equal(t, d.ReceivedAt, r.ReceivedAt)
			assert.Nil(t, r.By)
			return lifecycle.Tender{ID: tender, TenantID: f.tenant, State: lifecycle.StateReceived}, 1, nil
		})
	stored := f.storesHandover(true)
	f.storesVersions()

	got, err := f.svc.Deliver(context.Background(), f.system(), d)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.HandoverNewTender, got.Handover.State)
	assert.Equal(t, tender, *got.Handover.TenderID)
	assert.Empty(t, stored.HoldReasons)
	require.Len(t, f.inserted, 1)
	assert.Equal(t, tender, *f.inserted[0].TenderID)
	assert.Equal(t, documents.ObjectKey(f.tenant, tender, f.inserted[0].ID), f.inserted[0].ObjectKey)
	assert.Equal(t, []string{lifecycle.EntryHandoverReceived, documents.EntryReceived}, f.entryTypes())
	assert.Equal(t, tender, f.entries[0].ChainKey)
}

func TestUploadSlotsForTheIntake(t *testing.T) {
	ctx := context.Background()
	file := func(name string, size int64) documents.Upload {
		return documents.Upload{ClientFileID: name, Name: name, SizeBytes: size, MediaType: "application/pdf", SHA256: strings.Repeat("a", 64)}
	}

	t.Run("one slot per file, with no duplicate named", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(3), presignTTL).Return(port.PresignedPut{URL: "u"}, nil).Times(21)
		files := make([]documents.Upload, 21)
		for i := range files {
			files[i] = file("a.pdf", 3)
		}
		slots, err := f.svc.UploadSlots(ctx, f.system(), files)
		require.NoError(t, err)
		require.Len(t, slots, 21)
		assert.Nil(t, slots[0].DuplicateOfID)
	})
	t.Run("an archive takes the archive bound", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(1<<20+1), presignTTL).Return(port.PresignedPut{URL: "u"}, nil)
		_, err := f.svc.UploadSlots(ctx, f.system(), []documents.Upload{file("a.ZIP", 1<<20+1)})
		require.NoError(t, err)
		_, err = f.svc.UploadSlots(ctx, f.system(), []documents.Upload{file("a.pdf", 1<<20+1)})
		assert.Equal(t, errcode.UploadTooLarge, codeFrom(t, err))
	})
	t.Run("more than 100 files, and a store that cannot sign", func(t *testing.T) {
		f := newHandoverFixture(t)
		_, err := f.svc.UploadSlots(ctx, f.system(), make([]documents.Upload, 101))
		assert.Equal(t, errcode.UploadBatchTooLarge, codeFrom(t, err))
		f.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(3), presignTTL).Return(port.PresignedPut{}, assert.AnError)
		_, err = f.svc.UploadSlots(ctx, f.system(), []documents.Upload{file("a.pdf", 3)})
		assert.ErrorIs(t, err, assert.AnError)
	})
}

func TestDeliverSettlesTheFilesOfANewTender(t *testing.T) {
	f := newHandoverFixture(t)
	triggers := lifecyclemocks.NewMockStageTriggers(gomock.NewController(t))
	f.svc.docs.WithStageTriggers(triggers)
	d := f.delivery("scope.pdf", "scope-again.pdf")
	client, tender := uuid.New(), uuid.New()
	f.unrecorded(d.MessageRef)
	f.staged(d)
	f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, *d.Sender).Return([]uuid.UUID{client}, nil)
	f.intake.EXPECT().CheckClient(gomock.Any(), f.tenant, &client).Return(portlc.Client{ID: client}, nil)
	f.intake.EXPECT().TenderBDDepartments(gomock.Any(), f.tenant).Return(nil)
	f.intake.EXPECT().RecordReceived(gomock.Any(), gomock.Any()).
		Return(lifecycle.Tender{ID: tender, TenantID: f.tenant, State: lifecycle.StateReceived}, int64(1), nil)
	f.storesHandover(true)
	first := f.docs.EXPECT().LiveOriginal(gomock.Any(), f.tenant, tender, d.Attachments[0].SHA256).
		Return(documents.Version{}, documents.ErrNotFound)
	f.docs.EXPECT().LiveOriginal(gomock.Any(), f.tenant, tender, d.Attachments[0].SHA256).
		Return(documents.Version{ID: d.Attachments[0].UploadID}, nil).After(first)
	f.storesVersions()
	f.objects.EXPECT().DeleteStaged(gomock.Any(), documents.StagingKey(f.tenant, d.Attachments[1].UploadID)).Return(nil)
	triggers.EXPECT().DocumentRole(gomock.Any(), f.tenant, tender, gomock.Any(), gomock.Any()).Times(2)

	_, err := f.svc.Deliver(context.Background(), f.system(), d)
	require.NoError(t, err)
}

func TestDeliverHoldsMailWhoseSenderIsNotOneKnownClient(t *testing.T) {
	two := []uuid.UUID{uuid.New(), uuid.New()}
	for name, expect := range map[string]func(f *handoverFixture){
		"two clients": func(f *handoverFixture) {
			f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, gomock.Any()).Return(two, nil)
		},
		"no answer": func(f *handoverFixture) {
			f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, gomock.Any()).Return(nil, assert.AnError)
		},
		"a client absent from the copy": func(f *handoverFixture) {
			f.matcher.EXPECT().MatchClients(gomock.Any(), f.tenant, gomock.Any()).Return(two[:1], nil)
			f.intake.EXPECT().CheckClient(gomock.Any(), f.tenant, gomock.Any()).
				Return(portlc.Client{}, errcode.New(errcode.ClientReferenceInvalid, ""))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandoverFixture(t)
			d := f.delivery()
			f.unrecorded(d.MessageRef)
			expect(f)
			stored := f.storesHandover(true)
			_, err := f.svc.Deliver(context.Background(), f.system(), d)
			require.NoError(t, err)
			assert.Equal(t, []lifecycle.HoldReason{lifecycle.HoldSenderUnknown}, stored.HoldReasons)
		})
	}
}

func TestDeliverAnswersARepeatFromTheStoredHandover(t *testing.T) {
	stored := lifecycle.Handover{ID: uuid.New(), State: lifecycle.HandoverRejected}

	t.Run("a recorded message", func(t *testing.T) {
		f := newHandoverFixture(t)
		d := f.delivery("scope.pdf")
		f.store.EXPECT().ByMessageRef(gomock.Any(), f.tenant, d.MessageRef).Return(stored, nil)
		got, err := f.svc.Deliver(context.Background(), f.system(), d)
		require.NoError(t, err)
		assert.Equal(t, DeliveryResult{Handover: stored, Duplicate: true}, got)
		assert.Empty(t, f.entries)
	})
	t.Run("two deliveries at once, the loser reading the winner", func(t *testing.T) {
		f := newHandoverFixture(t)
		d := f.delivery()
		d.SenderCheck = lifecycle.SenderFailed
		f.unrecorded(d.MessageRef)
		f.storesHandover(false)
		f.store.EXPECT().ByMessageRef(gomock.Any(), f.tenant, d.MessageRef).Return(stored, nil)
		got, err := f.svc.Deliver(context.Background(), f.system(), d)
		require.NoError(t, err)
		assert.Equal(t, DeliveryResult{Handover: stored, Duplicate: true}, got)
		assert.Empty(t, f.entries)
	})
}

func TestDeliverRefusals(t *testing.T) {
	refused := func(t *testing.T, f *handoverFixture, d Delivery, code errcode.Code) {
		t.Helper()
		_, err := f.svc.Deliver(context.Background(), f.system(), d)
		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, code, e.Code)
		assert.Empty(t, f.entries)
	}

	t.Run("a field the schema refuses", func(t *testing.T) {
		f := newHandoverFixture(t)
		d := f.delivery()
		d.MessageRef = ""
		refused(t, f, d, errcode.ValidationFailed)
	})
	t.Run("protected fields over 4 MiB", func(t *testing.T) {
		f := newHandoverFixture(t)
		d := f.delivery()
		d.MessageText = strings.Repeat("\x01", 1<<20)
		refused(t, f, d, errcode.HandoverTooLarge)
	})
	t.Run("an attachment with no staged object", func(t *testing.T) {
		f := newHandoverFixture(t)
		d := f.delivery("scope.pdf")
		f.store.EXPECT().ByMessageRef(gomock.Any(), f.tenant, d.MessageRef).Return(lifecycle.Handover{}, lifecycle.ErrNotFound)
		f.objects.EXPECT().Head(gomock.Any(), gomock.Any()).Return(port.ObjectInfo{}, port.ErrObjectMissing)
		refused(t, f, d, errcode.HandoverSourceInvalid)
	})
	t.Run("an upload id that is already recorded", func(t *testing.T) {
		f := newHandoverFixture(t)
		d := f.delivery("scope.pdf")
		d.SenderCheck = lifecycle.SenderFailed
		f.unrecorded(d.MessageRef)
		f.staged(d)
		f.storesHandover(true)
		f.docs.EXPECT().Insert(gomock.Any(), gomock.Any()).Return(documents.Version{}, false, nil)
		_, err := f.svc.Deliver(context.Background(), f.system(), d)
		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.HandoverSourceInvalid, e.Code)
	})
}
