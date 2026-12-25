package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	erasureJob = "erasure"
	// erasureRows is the rows one transaction changes (§19.4 step 3).
	erasureRows = 100
	// erasureRequests is the requests one run takes (§19.4 step 2).
	erasureRequests = 10
	erasureLease    = 15 * time.Minute
	// partnerSwapAttempts is how many times the partner list is read again after another write changed it (§7.6.11 step 2).
	partnerSwapAttempts = 3
	// erasureRowAttempts is how many times a page is read again while another write changes a row of it (§19.4 step 3).
	erasureRowAttempts = 3
)

var (
	errPartnerListMoved = errors.New("the partner list changed since it was read")
	errRowsMoved        = errors.New("rows kept changing while they were erased")
)

type ErasureDeps struct {
	Tx       port.Transactor
	Store    portlc.ErasureStore
	Partners portcomm.PartnerStore
	// Handovers holds the mail whose sender an erasure removes.
	Handovers portlc.ErasureHandovers
	Versions  portlc.VersionEraser
	Crypto    port.Encrypter
	Evidence  port.EvidenceLog
	Outbox    port.Outbox
	Log       port.Logger
	// Requests is the requests one run takes; zero is the default.
	Requests int
	// Metrics receives the age of the oldest pending request after each run; nil sets no gauge.
	Metrics portlc.ErasureBacklogMetrics
}

// Erasure is the job that applies pending erasure requests (§19.4). It runs under the retention purge role.
type Erasure struct {
	d     ErasureDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewErasure(d ErasureDeps) *Erasure {
	if d.Requests <= 0 {
		d.Requests = erasureRequests
	}
	return &Erasure{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// RunOnce applies the pending requests it claims and returns how many it completed. A request that fails stays pending
// for the lease to lapse, and the run reports the failure. The run ends by setting the age of the oldest pending request
// (§13.4, TenderErasureRequestStuck); a failed read leaves the gauge as it was and is reported.
func (e *Erasure) RunOnce(ctx context.Context) (int, error) {
	claims, err := e.d.Store.ClaimPrivacyRequests(ctx, lifecycle.PrivacyKindErasure, e.d.Requests, erasureLease)
	if err != nil {
		return 0, err
	}
	done := 0
	var errs []error
	for _, c := range claims {
		ok, err := e.apply(ctx, c)
		if err != nil {
			e.d.Log.Error("erasure failed", map[string]any{"cronjob": erasureJob, "request_id": c.RequestID, "error": err.Error()})
			errs = append(errs, fmt.Errorf("request %s: %w", c.RequestID, err))
			continue
		}
		if ok {
			done++
		}
	}
	if e.d.Metrics != nil {
		age, err := e.d.Store.OldestPendingErasureAge(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("oldest pending erasure age: %w", err))
		} else {
			e.d.Metrics.ErasureOldestPendingAge(age)
		}
	}
	return done, errors.Join(errs...)
}

func (e *Erasure) apply(ctx context.Context, c portlc.PrivacyClaim) (bool, error) {
	req, err := e.d.Store.PrivacyRequest(ctx, c.TenantID, c.RequestID)
	if err != nil {
		return false, err
	}
	counts := map[string]int64{}
	switch req.SubjectKind {
	case lifecycle.SubjectUser:
		err = e.eraseUser(ctx, req, counts)
	case lifecycle.SubjectContact:
		if req.ContactOwnerKind != nil && *req.ContactOwnerKind == lifecycle.OwnerHandoverSender {
			err = e.eraseSender(ctx, req, counts)
			break
		}
		err = e.eraseContact(ctx, req, counts)
	case lifecycle.SubjectDocumentVersion:
		err = e.eraseVersion(ctx, req, counts)
	default:
		err = fmt.Errorf("erasure: unknown subject kind %q", req.SubjectKind)
	}
	if err != nil {
		return false, err
	}
	return e.complete(ctx, req, counts)
}

// eraseUser tombstones the protected texts the person authored, redacts their decisions and responses, and deletes their
// drafting preferences and section drafts (§19.4 step 3). Rows, ids and hashes stay.
func (e *Erasure) eraseUser(ctx context.Context, req lifecycle.PrivacyRequest, counts map[string]int64) error {
	user := *req.SubjectUserID
	// Every table the erasure reaches is counted, so a table with nothing to erase reads as zero (§19.4 step 7).
	for _, table := range slices.Concat(lifecycle.ErasureTables, lifecycle.RedactedTables, []string{lifecycle.TablePreference, lifecycle.TableDraft}) {
		counts[table] = 0
	}
	for _, table := range lifecycle.ErasureTables {
		if err := e.tombstoneTable(ctx, req, user, table, counts); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	for _, table := range lifecycle.RedactedTables {
		for {
			var n int64
			err := e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
				var err error
				n, err = e.d.Store.Redact(ctx, table, req.TenantID, user, erasureRows)
				return err
			})
			if err != nil {
				return fmt.Errorf("%s: %w", table, err)
			}
			counts[table] += n
			if n < erasureRows {
				break
			}
		}
	}
	var preferences int64
	err := e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		var err error
		preferences, err = e.d.Store.DeletePreferences(ctx, req.TenantID, user)
		return err
	})
	if err != nil {
		return fmt.Errorf("%s: %w", lifecycle.TablePreference, err)
	}
	counts[lifecycle.TablePreference] += preferences
	for {
		var n int64
		err := e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
			var err error
			n, err = e.d.Store.DeleteDrafts(ctx, req.TenantID, user, erasureRows)
			return err
		})
		if err != nil {
			return fmt.Errorf("%s: %w", lifecycle.TableDraft, err)
		}
		counts[lifecycle.TableDraft] += n
		if n < erasureRows {
			return nil
		}
	}
}

// tombstoneTable replaces the value of each row of the person with an encrypted tombstone under the row's own transit
// context, a page at a time. The key service is a peer, so each page is decrypted and sealed before its transaction, and
// the transaction replaces a value only while it still holds the ciphertext that was read (§19.4 step 3).
func (e *Erasure) tombstoneTable(ctx context.Context, req lifecycle.PrivacyRequest, user uuid.UUID, table string, counts map[string]int64) error {
	after := uuid.Nil
	for {
		page, err := e.d.Store.AuthoredPage(ctx, table, req.TenantID, user, after, erasureRows)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := e.tombstonePage(ctx, req, user, table, after, page, counts); err != nil {
			return err
		}
		after = page[len(page)-1].ID
		if len(page) < erasureRows {
			return nil
		}
	}
}

// tombstonePage replaces the values of one page. A row another write changed since its read is passed over by the
// replace, so the page is read again; a row by then empty or a tombstone is done (§19.4 steps 3 and 7).
func (e *Erasure) tombstonePage(ctx context.Context, req lifecycle.PrivacyRequest, user uuid.UUID, table string, after uuid.UUID,
	page []lifecycle.AuthoredRow, counts map[string]int64,
) error {
	for attempt := 1; ; attempt++ {
		changes, err := e.tombstones(ctx, req, table, page)
		if err != nil || len(changes) == 0 {
			return err
		}
		var n int64
		err = e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
			var err error
			n, err = e.d.Store.ReplaceProtected(ctx, table, req.TenantID, changes)
			return err
		})
		if err != nil {
			return err
		}
		counts[table] += n
		if n == int64(len(changes)) {
			return nil
		}
		if attempt == erasureRowAttempts {
			return errRowsMoved
		}
		if page, err = e.d.Store.AuthoredPage(ctx, table, req.TenantID, user, after, erasureRows); err != nil {
			return err
		}
	}
}

func (e *Erasure) tombstones(ctx context.Context, req lifecycle.PrivacyRequest, table string, page []lifecycle.AuthoredRow) ([]lifecycle.RowChange, error) {
	var held []port.Protected
	var rows []lifecycle.AuthoredRow
	for _, r := range page {
		if r.Protected == "" {
			continue
		}
		held = append(held, port.Protected{Table: table, RowID: r.ID, Ciphertext: r.Protected})
		rows = append(rows, r)
	}
	if len(held) == 0 {
		return nil, nil
	}
	plain, err := e.d.Crypto.Decrypt(ctx, req.TenantID, held)
	if err != nil {
		return nil, err
	}
	at := e.now().UTC()
	var changes []lifecycle.RowChange
	for i, r := range rows {
		if lifecycle.IsTombstone(plain[i]) {
			continue
		}
		sealed, err := e.d.Crypto.Encrypt(ctx, req.TenantID, table, r.ID, lifecycle.Tombstone(at, req.ID))
		if err != nil {
			return nil, err
		}
		changes = append(changes, lifecycle.RowChange{ID: r.ID, Old: r.Protected, New: sealed})
	}
	return changes, nil
}

// eraseContact blanks the contact name of the partner entry in the encrypted list on the Tender, keeping the entry and its
// id. The list is sealed outside the transaction and swapped in as a partner write does (§7.6.11 step 2, §19.4 step 4). An
// entry that is gone or already erased changes nothing.
func (e *Erasure) eraseContact(ctx context.Context, req lifecycle.PrivacyRequest, counts map[string]int64) error {
	tenderID, entryID := *req.ContactOwnerID, *req.ContactEntryID
	for range partnerSwapAttempts {
		prev, err := e.d.Partners.Protected(ctx, req.TenantID, tenderID)
		if err != nil {
			if errors.Is(err, commercial.ErrNotFound) {
				return nil
			}
			return err
		}
		if prev == nil {
			return nil
		}
		plain, err := e.d.Crypto.Decrypt(ctx, req.TenantID, []port.Protected{{Table: commercial.TablePartners, RowID: tenderID, Ciphertext: *prev}})
		if err != nil {
			return err
		}
		var list commercial.Partners
		if err := json.Unmarshal(plain[0], &list); err != nil {
			return err
		}
		i, ok := list.Find(entryID)
		if !ok || list[i].ContactName == nil {
			return nil
		}
		list[i].ContactName = nil
		next, err := json.Marshal(list)
		if err != nil {
			return err
		}
		sealed, err := e.d.Crypto.Encrypt(ctx, req.TenantID, commercial.TablePartners, tenderID, next)
		if err != nil {
			return err
		}
		err = e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
			if err := e.d.Store.LockTender(ctx, req.TenantID, tenderID); err != nil {
				return err
			}
			if err := e.d.Partners.Replace(ctx, req.TenantID, tenderID, prev, sealed); err != nil {
				if errors.Is(err, commercial.ErrNotFound) {
					return errPartnerListMoved
				}
				return err
			}
			return nil
		})
		switch {
		case err == nil:
			counts["tender_partner"]++
			return nil
		case errors.Is(err, errPartnerListMoved):
			continue
		case errors.Is(err, lifecycle.ErrNotFound):
			return nil
		default:
			return err
		}
	}
	return errPartnerListMoved
}

// tableHandover is the table whose protected column holds a mail's sender.
const tableHandover = "handover"

// eraseSender removes the sender from the encrypted content of a handover, keeping the rest of the mail (§19.4 step 5).
// A handover holds one sender, so the request's entry id selects nothing. Text already cleared stays cleared.
func (e *Erasure) eraseSender(ctx context.Context, req lifecycle.PrivacyRequest, counts map[string]int64) error {
	id := *req.ContactOwnerID
	var h lifecycle.Handover
	err := e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		var err error
		h, err = e.d.Handovers.GetHandover(ctx, req.TenantID, id)
		return err
	})
	if errors.Is(err, lifecycle.ErrNotFound) || (err == nil && h.Protected == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	plain, err := e.d.Crypto.Decrypt(ctx, req.TenantID, []port.Protected{{Table: tableHandover, RowID: id, Ciphertext: *h.Protected}})
	if err != nil {
		return err
	}
	content, err := lifecycle.DecodeHandoverContent(plain[0])
	if err != nil {
		return err
	}
	if content.Sender == nil {
		return nil
	}
	content.Sender = nil
	next, err := content.Encode()
	if err != nil {
		return err
	}
	sealed, err := e.d.Crypto.Encrypt(ctx, req.TenantID, tableHandover, id, next)
	if err != nil {
		return err
	}
	err = e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		return e.d.Handovers.Protected(ctx, req.TenantID, id, sealed)
	})
	if err == nil {
		counts[tableHandover]++
	}
	return err
}

// eraseVersion purges the version through the Documents module's version purge with the deleted reason erasure (§19.4 step 6).
func (e *Erasure) eraseVersion(ctx context.Context, req lifecycle.PrivacyRequest, counts map[string]int64) error {
	// The retention purge deleted the version and its foreign key cleared the request's reference: nothing is left to erase.
	if req.DocumentVersionID == nil {
		return nil
	}
	purged, err := e.d.Versions.EraseVersion(ctx, req.TenantID, *req.DocumentVersionID)
	if err != nil {
		return err
	}
	if purged {
		counts["document_version"]++
	}
	return nil
}

// complete sets the request completed, appends ErasureApplied and enqueues TenderErasureApplied in one transaction (§19.4 step 7).
// A request another run completed first changes nothing.
func (e *Erasure) complete(ctx context.Context, req lifecycle.PrivacyRequest, counts map[string]int64) (bool, error) {
	done := false
	err := e.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		got, ok, err := e.d.Store.Complete(ctx, req.TenantID, req.ID, counts)
		if err != nil || !ok {
			return err
		}
		if _, err := e.d.Evidence.Append(ctx, evidence.Draft{
			ID: e.newID(), TenantID: req.TenantID, ChainKey: req.TenantID, OccurredAt: e.now().UTC(), EntryType: lifecycle.EntryErasureApplied,
			Actor: evidence.JobActor(erasureJob), Payload: lifecycle.ErasureAppliedFacts(got, counts),
		}); err != nil {
			return err
		}
		done = true
		return e.d.Outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventErasureApplied, TenantID: req.TenantID, OrderingKey: req.TenantID, Subject: req.TenantID.String(),
			Payload: lifecycle.ErasureAppliedEvent(got, counts),
		})
	})
	return done, err
}
