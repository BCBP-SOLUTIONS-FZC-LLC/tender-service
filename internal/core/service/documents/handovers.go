package documents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Delivery and its parts are the request of the delivery route.
type (
	Delivery      = lifecycle.Delivery
	DeliveredFile = lifecycle.DeliveredFile
	DeliveredLink = lifecycle.DeliveredLink
	LeftOutFile   = lifecycle.LeftOutFile
)

// DeliveryResult is what a delivery, or a repeat of it, answers.
type DeliveryResult struct {
	Handover  lifecycle.Handover
	Duplicate bool
}

// Handovers holds the use cases of mail handovers (LLD §7.1.15 to §7.1.19, §7.2.23). It files versions with the rules
// of Documents.
type Handovers struct {
	docs     *Documents
	store    portlc.HandoverStore
	versions portdoc.HandoverVersions
	intake   portlc.TenderIntake
	matcher  portdoc.ClientMatcher
	crypto   port.Encrypter
	claims   portlc.HandoverClaimer
	tx       port.Transactor
}

func NewHandovers(docs *Documents, store portlc.HandoverStore, versions portdoc.HandoverVersions, intake portlc.TenderIntake,
	matcher portdoc.ClientMatcher, crypto port.Encrypter,
) *Handovers {
	return &Handovers{docs: docs, store: store, versions: versions, intake: intake, matcher: matcher, crypto: crypto}
}

const (
	handoverTable     = "handover"
	maxProtectedBytes = 4 << 20
	maxTitleRunes     = 300
	untitledEnquiry   = "Enquiry received by mail"
	archiveSuffix     = ".zip"
	mailJob           = "mail_handover"
	// The counted results of LLD §17.2.
	handoverReceived  = "received"
	handoverDuplicate = "duplicate"
	handoverHeld      = "held"
	handoverMatched   = "matched"
	handoverRefused   = "refused"
)

// maxIntakeSlots is the most files one slot request of the intake names (LLD §5.2.1.12.7).
const maxIntakeSlots = 100

// UploadSlots gives the intake one staging slot per file. A file belongs to no Tender yet, so no duplicate is named.
func (h *Handovers) UploadSlots(ctx context.Context, id identity.Identity, files []documents.Upload) ([]documents.Slot, error) {
	if len(files) > maxIntakeSlots {
		return nil, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	for _, f := range files {
		if err := h.docs.checkSize(f.SizeBytes, isArchiveName(f.Name)); err != nil {
			return nil, err
		}
	}
	return h.docs.slots(ctx, id.TenantID, files, func(string) (documents.Version, error) { return documents.Version{}, documents.ErrNotFound })
}

func isArchiveName(name string) bool { return strings.HasSuffix(strings.ToLower(name), archiveSuffix) }

// errRecorded rolls back a delivery that lost its message reference to a concurrent one.
var errRecorded = errors.New("message already recorded")

// Deliver records a mail once: it files the mail of a known contact as a new Tender and holds every other (LLD §7.1.15).
func (h *Handovers) Deliver(ctx context.Context, id identity.Identity, d Delivery) (DeliveryResult, error) {
	res, err := h.deliver(ctx, id, d)
	switch {
	case err != nil:
		h.count(handoverRefused)
	case res.Duplicate:
		h.count(handoverDuplicate)
	default:
		h.count(handoverReceived)
		if res.Handover.State == lifecycle.HandoverHeld {
			h.count(handoverHeld)
		} else {
			h.count(handoverMatched)
		}
	}
	return res, err
}

func (h *Handovers) count(result string) { h.docs.metrics.HandoverResult(result) }

func (h *Handovers) deliver(ctx context.Context, id identity.Identity, d Delivery) (DeliveryResult, error) {
	if bad := d.Invalid(); len(bad) > 0 {
		e := errcode.New(errcode.ValidationFailed, "")
		for _, f := range bad {
			e = e.WithFields(*f)
		}
		return DeliveryResult{}, e
	}
	plain, err := d.Content().Encode()
	if err != nil {
		return DeliveryResult{}, err
	}
	if len(plain) > maxProtectedBytes {
		return DeliveryResult{}, errcode.New(errcode.HandoverTooLarge, "")
	}
	if res, err := h.recorded(ctx, id.TenantID, d.MessageRef); !errors.Is(err, lifecycle.ErrNotFound) {
		return res, err
	}
	drafts, err := h.attachments(ctx, id.TenantID, d)
	if err != nil {
		return DeliveryResult{}, err
	}
	holdDays, err := h.store.HoldDays(ctx, id.TenantID)
	if err != nil {
		return DeliveryResult{}, err
	}
	facts, client, err := h.facts(ctx, id.TenantID, d)
	if err != nil {
		return DeliveryResult{}, err
	}
	handover := lifecycle.Handover{
		ID: h.docs.newID(), TenantID: id.TenantID, MessageRef: d.MessageRef, ReceivedAt: d.ReceivedAt, ThreadRefs: d.ThreadRefs,
		SenderCheck: d.SenderCheck, MailKind: d.MailKind, MailKindSource: d.MailKindSource, MailKindConfidence: d.MailKindConfidence,
		Unreadable: d.Unreadable, HoldReasons: facts.HoldReasons(), MatchedTenderID: facts.Matched, State: lifecycle.HandoverHeld,
	}
	if d.InternetMessageID != "" {
		handover.InternetMessageID = &d.InternetMessageID
	}
	sealed, err := h.crypto.Encrypt(ctx, id.TenantID, handoverTable, handover.ID, plain)
	if err != nil {
		return DeliveryResult{}, err
	}
	handover.Protected = &sealed
	var out lifecycle.Handover
	if len(handover.HoldReasons) == 0 {
		out, err = h.file(ctx, id, d, handover, holdDays, drafts, client)
	} else {
		out, err = h.hold(ctx, id, d, handover, holdDays, drafts)
	}
	if errors.Is(err, errRecorded) {
		return h.recorded(ctx, id.TenantID, d.MessageRef)
	}
	return DeliveryResult{Handover: out}, err
}

func (h *Handovers) recorded(ctx context.Context, tenantID uuid.UUID, messageRef string) (DeliveryResult, error) {
	stored, err := h.store.ByMessageRef(ctx, tenantID, messageRef)
	if err != nil {
		return DeliveryResult{}, err
	}
	return DeliveryResult{Handover: stored, Duplicate: true}, nil
}

// attachments checks the staged files and drafts their versions in the order of their ids (LLD §7.1.15 steps 5 to 7).
func (h *Handovers) attachments(ctx context.Context, tenantID uuid.UUID, d Delivery) ([]documents.Version, error) {
	prof, err := h.docs.profiles.Latest(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	files := slices.Clone(d.Attachments)
	slices.SortFunc(files, func(a, b DeliveredFile) int { return slices.Compare(a.UploadID[:], b.UploadID[:]) })
	drafts := make([]documents.Version, len(files))
	for i, f := range files {
		err := h.docs.checkStaged(ctx, tenantID, documents.Recording{
			UploadID: f.UploadID, Upload: documents.Upload{Name: f.Name, SizeBytes: f.SizeBytes, MediaType: f.MediaType, SHA256: f.SHA256},
		})
		if e, ok := errcode.As(err); ok && (e.Code == errcode.UploadObjectMissing || e.Code == errcode.UploadHashMismatch) {
			return nil, errcode.New(errcode.HandoverSourceInvalid, "")
		}
		if err != nil {
			return nil, err
		}
		role, conf := claimRole(prof, f.Name, f.MediaType)
		if f.DocumentRole != nil && prof.HasRole(*f.DocumentRole) {
			role, conf = *f.DocumentRole, 0.5
		}
		name := f.Name
		drafts[i] = documents.Version{
			ID: f.UploadID, TenantID: tenantID, ContentHash: f.SHA256, SizeBytes: f.SizeBytes, MediaType: f.MediaType, Name: &name,
			Role: role, RoleSource: documents.RoleClaim, RoleConfidence: conf, Source: documents.SourceMailAttachment,
			MailLinkNo: f.LinkNo, DocumentID: h.docs.newID(), VersionNo: 1,
		}
		if f.LinkNo != nil {
			drafts[i].Source = documents.SourceMailLink
		}
		if isArchiveName(f.Name) {
			pending := "pending"
			drafts[i].ArchiveExpansion = &pending
		}
	}
	return drafts, nil
}

// facts matches the mail against the live Tenders and, when nothing else holds it, asks who the sender is. It answers
// the client of a known contact (LLD §7.1.15 steps 9 and 10).
func (h *Handovers) facts(ctx context.Context, tenantID uuid.UUID, d Delivery) (lifecycle.HandoverFacts, *portlc.Client, error) {
	facts := lifecycle.HandoverFacts{Unreadable: d.Unreadable, SenderCheck: d.SenderCheck, MailKind: d.MailKind}
	thread, err := h.store.ThreadMatches(ctx, tenantID, d.ThreadRefs)
	if err != nil {
		return facts, nil, err
	}
	refs, err := h.store.ReferenceCandidates(ctx, tenantID)
	if err != nil {
		return facts, nil, err
	}
	facts.Matched = lifecycle.SuggestTender(thread, refs, d.Subject, d.MessageText)
	if d.Sender == nil || !facts.AsksSender(true) {
		return facts, nil, nil
	}
	facts.SenderAsked = true
	// No answer leaves the sender unknown, and the mail is held.
	clients, err := h.matcher.MatchClients(ctx, tenantID, *d.Sender)
	if err != nil || len(clients) != 1 {
		return facts, nil, nil //nolint:nilerr // held for a person
	}
	client, err := h.intake.CheckClient(ctx, tenantID, &clients[0])
	if e, ok := errcode.As(err); ok && (e.Code == errcode.ClientReferenceInvalid || e.Code == errcode.ClientArchived) {
		return facts, nil, nil
	}
	if err != nil {
		return facts, nil, err
	}
	facts.SenderKnown = true
	return facts, &client, nil
}

// hold records a mail for a person, with its versions under no Tender (LLD §7.1.15 step 12).
func (h *Handovers) hold(ctx context.Context, id identity.Identity, d Delivery, handover lifecycle.Handover, holdDays int,
	drafts []documents.Version,
) (lifecycle.Handover, error) {
	links := d.FileLinks()
	departments := h.linkAudience(ctx, id.TenantID, links)
	for i := range drafts {
		drafts[i].HandoverID = &handover.ID
		drafts[i].ObjectKey = documents.HandoverObjectKey(id.TenantID, handover.ID, drafts[i].ID)
	}
	var out lifecycle.Handover
	_, _, err := h.docs.writes.Local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
		var err error
		if out, err = h.insert(ctx, handover, holdDays, links); err != nil {
			return idempotency.Result{}, err
		}
		for _, v := range drafts {
			v.ReceivedAt = h.docs.now()
			_, inserted, err := h.docs.store.Insert(ctx, v)
			if err == nil && !inserted {
				err = errcode.New(errcode.HandoverSourceInvalid, "")
			}
			if err != nil {
				return idempotency.Result{}, err
			}
		}
		chain := id.TenantID
		if out.MatchedTenderID != nil {
			chain = *out.MatchedTenderID
		}
		seq, err := h.received(ctx, id, chain, out, len(drafts), len(links))
		if err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{}, h.linksPending(ctx, out, links, departments, seq)
	})
	return out, err
}

// file records the mail of a known contact as a new Tender (LLD §7.1.15 step 13).
func (h *Handovers) file(ctx context.Context, id identity.Identity, d Delivery, handover lifecycle.Handover, holdDays int,
	drafts []documents.Version, client *portlc.Client,
) (lifecycle.Handover, error) {
	links := d.FileLinks()
	departments := h.intake.TenderBDDepartments(ctx, id.TenantID)
	in := lifecycle.NewTender{Title: enquiryTitle(d.Subject), ClientID: &client.ID}
	in.TakeClientDetails(client.Sector, client.Region)
	handover.State = lifecycle.HandoverNewTender
	var out lifecycle.Handover
	var recorded []documents.Version
	var dupObjects []string
	err := rerunOnOriginal(func() error {
		_, _, err := h.docs.writes.Local(ctx, id.TenantID, nil, func(ctx context.Context) (idempotency.Result, error) {
			recorded, dupObjects = nil, nil
			t, _, err := h.intake.RecordReceived(ctx, portlc.ReceivedTender{
				TenantID: id.TenantID, Input: in, ReceivedAt: d.ReceivedAt, TraceID: id.RequestID, Departments: departments,
			})
			if err != nil {
				return idempotency.Result{}, err
			}
			filed := handover
			filed.TenderID = &t.ID
			if out, err = h.insert(ctx, filed, holdDays, links); err != nil {
				return idempotency.Result{}, err
			}
			seq, err := h.received(ctx, id, t.ID, out, len(drafts), len(links))
			if err != nil {
				return idempotency.Result{}, err
			}
			for _, v := range drafts {
				v.TenderID, v.HandoverID = &t.ID, &filed.ID
				v.ObjectKey = documents.ObjectKey(id.TenantID, t.ID, v.ID)
				got, dup, err := h.docs.insert(ctx, evidence.JobActor(mailJob), id.RequestID, t, v, nil, nil)
				if e, ok := errcode.As(err); ok && e.Code == errcode.UploadNotFound {
					err = errcode.New(errcode.HandoverSourceInvalid, "")
				}
				if err != nil {
					return idempotency.Result{}, err
				}
				if got.HandoverID == nil || *got.HandoverID != filed.ID {
					return idempotency.Result{}, errcode.New(errcode.HandoverSourceInvalid, "")
				}
				recorded = append(recorded, got)
				if dup {
					dupObjects = append(dupObjects, documents.StagingKey(id.TenantID, v.ID))
				}
			}
			return idempotency.Result{}, h.linksPending(ctx, out, links, departments, seq)
		})
		return err
	})
	if err == nil {
		h.docs.settle(ctx, id.TenantID, *out.TenderID, recorded, dupObjects)
	}
	return out, err
}

func (h *Handovers) insert(ctx context.Context, handover lifecycle.Handover, holdDays int, links []lifecycle.FileLink) (lifecycle.Handover, error) {
	out, inserted, err := h.store.InsertHandover(ctx, handover, holdDays)
	if err == nil && !inserted {
		err = errRecorded
	}
	if err != nil {
		return out, err
	}
	for _, l := range links {
		l.HandoverID = out.ID
		if err := h.store.InsertLink(ctx, out.TenantID, l); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (h *Handovers) received(ctx context.Context, id identity.Identity, chain uuid.UUID, handover lifecycle.Handover, files, links int) (int64, error) {
	reasons := make([]any, len(handover.HoldReasons))
	for i, r := range handover.HoldReasons {
		reasons[i] = string(r)
	}
	return h.append(ctx, id.TenantID, chain, lifecycle.EntryHandoverReceived, evidence.JobActor(mailJob), id.RequestID, map[string]any{
		"handover_id": handover.ID, "state": string(handover.State), "tender_id": optUUID(handover.TenderID),
		"matched_tender_id": optUUID(handover.MatchedTenderID), "hold_reasons": reasons, "attachment_count": files, "link_count": links,
	})
}

func (h *Handovers) append(ctx context.Context, tenantID, chain uuid.UUID, entryType string, actor evidence.Actor, trace string,
	payload map[string]any,
) (int64, error) {
	e, err := h.docs.evidence.Append(ctx, evidence.Draft{
		ID: h.docs.newID(), TenantID: tenantID, ChainKey: chain, OccurredAt: h.docs.now(), EntryType: entryType,
		Actor: actor, Payload: payload, TraceID: trace,
	})
	return e.Seq, err
}

// linkAudience is read before the transaction, and only for a mail with a link to download.
func (h *Handovers) linkAudience(ctx context.Context, tenantID uuid.UUID, links []lifecycle.FileLink) []uuid.UUID {
	if lifecycle.Outstanding(links) == 0 {
		return nil
	}
	return h.intake.TenderBDDepartments(ctx, tenantID)
}

// linksPending sends the one notice of a mail with links that need a download (LLD §6.2.1.38).
func (h *Handovers) linksPending(ctx context.Context, handover lifecycle.Handover, links []lifecycle.FileLink,
	departments []uuid.UUID, seq int64,
) error {
	pending := lifecycle.Outstanding(links)
	if pending == 0 {
		return nil
	}
	payload := map[string]any{
		"handover_id": handover.ID, "link_count": pending, "occurred_at": h.docs.now().UTC().Format(time.RFC3339Nano),
		"chain_seq": seq, "recipients": lifecycle.Recipients(false, departments, nil),
	}
	key := handover.ID
	if handover.TenderID != nil {
		payload["tender_id"], key = *handover.TenderID, *handover.TenderID
	}
	return h.docs.outbox.Enqueue(ctx, port.Event{
		Type: lifecycle.EventMailLinksPending, TenantID: handover.TenantID, OrderingKey: key, Subject: key.String(), Payload: payload,
	})
}
