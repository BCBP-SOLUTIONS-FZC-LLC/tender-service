package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	subjectAccessJob      = "subject_access"
	subjectAccessLease    = 15 * time.Minute
	subjectAccessPage     = 100
	subjectAccessEvidence = 500
	// exportKeyTable is the key context of an export: its data key is wrapped for the request row (§19.5 step 8).
	exportKeyTable = "privacy_request"
)

type SubjectAccessDeps struct {
	Tx     port.Transactor
	Store  portlc.SubjectAccessStore
	Grants port.Grants
	Crypto port.Encrypter
	// RecordKeys keys the export document (§3.10).
	RecordKeys port.RecordKeys
	Objects    port.ObjectStore
	Removal    port.RetentionObjects
	Evidence   port.EvidenceLog
	Log        port.Logger
	// Requests is the requests one run takes; zero takes one, the chart's batch for this job.
	Requests int
	// Days is how long an export stays (SUBJECT_ACCESS_EXPORT_DAYS).
	Days int
	// Now is the clock of the export; zero reads the host clock.
	Now func() time.Time
}

// SubjectAccess is the job that builds the export of a subject access request and removes it when it expires (§19.5). It
// reads the log and the projections and changes no Tender record.
type SubjectAccess struct {
	d     SubjectAccessDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewSubjectAccess(d SubjectAccessDeps) *SubjectAccess {
	if d.Requests <= 0 {
		d.Requests = 1
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	return &SubjectAccess{d: d, now: now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// RunOnce builds the exports of the pending requests it claims, then removes the exports that have expired, and returns
// how many it completed and expired. A failed request stays pending until its lease lapses.
func (j *SubjectAccess) RunOnce(ctx context.Context) (int, error) {
	var errs []error
	n := 0
	claims, err := j.d.Store.ClaimPrivacyRequests(ctx, lifecycle.PrivacyKindSubjectAccess, j.d.Requests, subjectAccessLease)
	if err != nil {
		errs = append(errs, err)
	}
	for _, c := range claims {
		if err := j.build(ctx, c); err != nil {
			j.d.Log.Error("subject access export failed", map[string]any{"cronjob": subjectAccessJob, "request_id": c.RequestID, "error": err.Error()})
			errs = append(errs, fmt.Errorf("request %s: %w", c.RequestID, err))
			continue
		}
		n++
	}
	expired, err := j.expire(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	return n + expired, errors.Join(errs...)
}

// expire deletes the export object of each request past its expiry and sets the request expired (§19.5 step 9). The object
// goes first, so a failed delete leaves the request for the next run.
func (j *SubjectAccess) expire(ctx context.Context) (int, error) {
	claims, err := j.d.Store.ClaimExpiredExports(ctx, subjectAccessPage)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, c := range claims {
		if err := j.d.Removal.DeleteDocumentObject(ctx, lifecycle.ExportObjectKeyOf(c.TenantID, c.RequestID)); err != nil {
			errs = append(errs, fmt.Errorf("export %s: %w", c.RequestID, err))
			continue
		}
		var ok bool
		err := j.d.Tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
			var err error
			ok, err = j.d.Store.ExpireExport(ctx, c.TenantID, c.RequestID)
			return err
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// exportText is a text the subject authored.
type exportText struct {
	Kind     string          `json:"kind"`
	ID       uuid.UUID       `json:"id"`
	TenderID *uuid.UUID      `json:"tender_id,omitempty"`
	Text     json.RawMessage `json:"text"`
}

type exportEntry struct {
	ID         uuid.UUID `json:"id"`
	EntryType  string    `json:"entry_type"`
	OccurredAt string    `json:"occurred_at"`
	ChainKey   uuid.UUID `json:"chain_key"`
	Seq        int64     `json:"seq"`
}

type exportVersion struct {
	EntryID    *uuid.UUID `json:"entry_id,omitempty"`
	OccurredAt string     `json:"occurred_at"`
	VersionID  uuid.UUID  `json:"document_version_id"`
	Name       *string    `json:"name"`
	TenderID   *uuid.UUID `json:"tender_id,omitempty"`
}

type exportWithheld struct {
	TenderID uuid.UUID `json:"tender_id"`
	Kind     string    `json:"kind"`
	Count    int       `json:"count"`
	Withheld bool      `json:"withheld"`
}

type exportDocument struct {
	RequestID           uuid.UUID           `json:"request_id"`
	SubjectID           uuid.UUID           `json:"subject_id"`
	GeneratedAt         string              `json:"generated_at"`
	EvidenceEntries     []exportEntry       `json:"evidence_entries"`
	Texts               []exportText        `json:"texts"`
	UploadedVersions    []exportVersion     `json:"uploaded_versions"`
	DraftingPreferences []portlc.Preference `json:"drafting_preferences"`
	Withheld            []exportWithheld    `json:"withheld"`
}

// build reads what the service holds about the subject, encrypts it as one document, puts it in the bucket and completes
// the request with the SubjectAccessCompleted entry in one transaction. The key service and the bucket are peers, so
// neither is called inside a transaction (§19.5 steps 2 to 8).
func (j *SubjectAccess) build(ctx context.Context, c portlc.PrivacyClaim) error {
	var req lifecycle.PrivacyRequest
	if err := j.d.Tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
		var err error
		req, err = j.d.Store.PrivacyRequest(ctx, c.TenantID, c.RequestID)
		return err
	}); err != nil {
		return err
	}
	if req.State != lifecycle.PrivacyPending {
		return nil
	}
	doc, err := j.collect(ctx, req)
	if err != nil {
		return err
	}
	body, plain, err := j.seal(ctx, req, doc)
	if err != nil {
		return err
	}
	plainSum := sha256.Sum256(plain)
	key := lifecycle.ExportObjectKeyOf(req.TenantID, req.ID)
	if err := j.put(ctx, key, body); err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	return j.d.Tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
		done, ok, err := j.d.Store.CompleteExport(ctx, req.TenantID, req.ID, key, int64(len(plain)), hex.EncodeToString(plainSum[:]), j.d.Days)
		if err != nil || !ok {
			return err
		}
		_, err = j.d.Evidence.Append(ctx, evidence.Draft{
			ID: j.newID(), TenantID: req.TenantID, ChainKey: req.TenantID, OccurredAt: j.now().UTC(), EntryType: lifecycle.EntrySubjectAccessCompleted,
			Actor: evidence.JobActor(subjectAccessJob), Payload: lifecycle.SubjectAccessCompletedFacts(done, *done.ExportExpiresAt, hex.EncodeToString(sum[:])),
		})
		return err
	})
}

func (j *SubjectAccess) collect(ctx context.Context, req lifecycle.PrivacyRequest) (exportDocument, error) {
	subject := *req.SubjectUserID
	doc := exportDocument{
		RequestID: req.ID, SubjectID: subject, GeneratedAt: j.now().UTC().Format(time.RFC3339),
		EvidenceEntries: []exportEntry{}, Texts: []exportText{}, UploadedVersions: []exportVersion{}, Withheld: []exportWithheld{},
	}
	if err := j.entries(ctx, req, &doc); err != nil {
		return doc, err
	}
	for _, table := range append(slices.Clone(lifecycle.ErasureTables), lifecycle.RedactedTables...) {
		if err := j.texts(ctx, req, table, &doc); err != nil {
			return doc, fmt.Errorf("%s: %w", table, err)
		}
	}
	if err := j.versions(ctx, req, &doc); err != nil {
		return doc, err
	}
	err := j.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		var err error
		doc.DraftingPreferences, err = j.d.Store.Preferences(ctx, req.TenantID, subject)
		return err
	})
	if err != nil {
		return doc, err
	}
	if doc.DraftingPreferences == nil {
		doc.DraftingPreferences = []portlc.Preference{}
	}
	return j.withhold(ctx, req, doc)
}

// entries lists the evidence entries whose actor is the subject, one partition range at a time from the month of the
// subject's oldest entry to the month of now, a page at a time within a range, in time order (§19.5 step 3).
func (j *SubjectAccess) entries(ctx context.Context, req lifecycle.PrivacyRequest, doc *exportDocument) error {
	var first time.Time
	var found bool
	err := j.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		var err error
		first, found, err = j.d.Store.FirstEvidenceAt(ctx, req.TenantID, *req.SubjectUserID)
		return err
	})
	if err != nil || !found {
		return err
	}
	for _, rng := range evidenceMonths(first, j.now()) {
		at, after := time.Time{}, uuid.Nil
		for {
			var page []portlc.EvidenceRef
			err := j.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
				var err error
				page, err = j.d.Store.EvidenceByActor(ctx, req.TenantID, *req.SubjectUserID, rng.from, rng.until, at, after, subjectAccessEvidence)
				return err
			})
			if err != nil {
				return err
			}
			for _, e := range page {
				doc.EvidenceEntries = append(doc.EvidenceEntries, exportEntry{
					ID: e.ID, EntryType: e.EntryType, OccurredAt: e.OccurredAt.UTC().Format(evidence.OccurredAtLayout), ChainKey: e.ChainKey, Seq: e.Seq,
				})
			}
			if len(page) < subjectAccessEvidence {
				break
			}
			last := page[len(page)-1]
			at, after = last.OccurredAt, last.ID
		}
	}
	return nil
}

// evidenceRange is one partition range of the evidence log, [from, until).
type evidenceRange struct{ from, until time.Time }

// evidenceMonths lists the calendar months in UTC, the width of an evidence_log partition (§3.9), from the month of first
// to the month of now. A first entry after now still gets its own month.
func evidenceMonths(first, now time.Time) []evidenceRange {
	month := func(t time.Time) time.Time {
		t = t.UTC()
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	// One month past now, so an entry stamped across a month boundary by a skewed clock is still read.
	last := month(now).AddDate(0, 1, 0)
	var out []evidenceRange
	for from := month(first); !from.After(last) || len(out) == 0; from = from.AddDate(0, 1, 0) {
		out = append(out, evidenceRange{from, from.AddDate(0, 1, 0)})
	}
	return out
}

// texts decrypts the texts the subject authored in one table. A tombstone or the redaction marker is an erased text and is
// left out (§19.5 step 4).
func (j *SubjectAccess) texts(ctx context.Context, req lifecycle.PrivacyRequest, table string, doc *exportDocument) error {
	after := uuid.Nil
	for {
		var page []lifecycle.AuthoredRow
		err := j.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
			var err error
			page, err = j.d.Store.AuthoredPage(ctx, table, req.TenantID, *req.SubjectUserID, after, subjectAccessPage)
			return err
		})
		if err != nil {
			return err
		}
		var held []port.Protected
		var rows []lifecycle.AuthoredRow
		for _, r := range page {
			if r.Protected == "" || r.Protected == lifecycle.Redacted {
				continue
			}
			held = append(held, port.Protected{Table: table, RowID: r.ID, Ciphertext: r.Protected})
			rows = append(rows, r)
		}
		if len(held) > 0 {
			plain, err := j.d.Crypto.Decrypt(ctx, req.TenantID, held)
			if err != nil {
				return err
			}
			for i, r := range rows {
				if lifecycle.IsTombstone(plain[i]) {
					continue
				}
				doc.Texts = append(doc.Texts, exportText{Kind: table, ID: r.ID, TenderID: r.TenderID, Text: textJSON(table, plain[i])})
			}
		}
		if len(page) < subjectAccessPage {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// textJSON is the value as JSON: the JSON a table stores stays as it is, and a plain text becomes a JSON string.
func textJSON(table string, plain []byte) json.RawMessage {
	if table != lifecycle.TablePostBidItem && json.Valid(plain) {
		return plain
	}
	b, _ := json.Marshal(string(plain))
	return b
}

func (j *SubjectAccess) versions(ctx context.Context, req lifecycle.PrivacyRequest, doc *exportDocument) error {
	at, after := time.Time{}, uuid.Nil
	for {
		var page []portlc.UploadedVersion
		err := j.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
			var err error
			page, err = j.d.Store.UploadedVersions(ctx, req.TenantID, *req.SubjectUserID, at, after, subjectAccessPage)
			return err
		})
		if err != nil {
			return err
		}
		for _, v := range page {
			out := exportVersion{OccurredAt: v.OccurredAt.UTC().Format(evidence.OccurredAtLayout), VersionID: v.VersionID, Name: v.Name, TenderID: v.TenderID}
			if v.Recorded {
				out.EntryID = &v.EntryID
			}
			doc.UploadedVersions = append(doc.UploadedVersions, out)
		}
		if len(page) < subjectAccessPage {
			return nil
		}
		last := page[len(page)-1]
		at, after = last.OccurredAt, last.EntryID
	}
}

// withhold replaces the items of a restricted Tender with a count when the requester holds no view grant on it (§19.5 step 7).
func (j *SubjectAccess) withhold(ctx context.Context, req lifecycle.PrivacyRequest, doc exportDocument) (exportDocument, error) {
	var tenders []uuid.UUID
	note := func(id *uuid.UUID) {
		if id != nil && !slices.Contains(tenders, *id) {
			tenders = append(tenders, *id)
		}
	}
	for _, t := range doc.Texts {
		note(t.TenderID)
	}
	for _, v := range doc.UploadedVersions {
		note(v.TenderID)
	}
	for _, e := range doc.EvidenceEntries {
		if e.ChainKey != req.TenantID {
			note(&e.ChainKey)
		}
	}
	if len(tenders) == 0 {
		return doc, nil
	}
	var restricted []uuid.UUID
	err := j.d.Tx.RunInTenantTx(ctx, req.TenantID, func(ctx context.Context) error {
		var err error
		restricted, err = j.d.Store.Restricted(ctx, req.TenantID, tenders)
		return err
	})
	if err != nil || len(restricted) == 0 {
		return doc, err
	}
	hidden := map[uuid.UUID]bool{}
	for chunk := range slices.Chunk(restricted, maxGrantPairs) {
		pairs := make([]port.GrantPair, len(chunk))
		for i, t := range chunk {
			pairs[i] = port.GrantPair{TenderID: t, UserID: req.RequestedBy}
		}
		grants, err := j.d.Grants.BatchCheck(ctx, req.TenantID, pairs)
		if err != nil {
			return doc, err
		}
		if len(grants) != len(pairs) {
			return doc, fmt.Errorf("subject access: the grant check answered %d of %d Tenders", len(grants), len(pairs))
		}
		for i, t := range chunk {
			hidden[t] = !grants[i].Allows(access.LevelView, j.now())
		}
	}
	counts := map[uuid.UUID]map[string]int{}
	count := func(tender uuid.UUID, kind string) {
		if counts[tender] == nil {
			counts[tender] = map[string]int{}
		}
		counts[tender][kind]++
	}
	texts := doc.Texts[:0:0]
	for _, t := range doc.Texts {
		if t.TenderID != nil && hidden[*t.TenderID] {
			count(*t.TenderID, t.Kind)
			continue
		}
		texts = append(texts, t)
	}
	versions := doc.UploadedVersions[:0:0]
	for _, v := range doc.UploadedVersions {
		if v.TenderID != nil && hidden[*v.TenderID] {
			count(*v.TenderID, "document_version")
			continue
		}
		versions = append(versions, v)
	}
	entries := doc.EvidenceEntries[:0:0]
	for _, e := range doc.EvidenceEntries {
		if hidden[e.ChainKey] {
			count(e.ChainKey, "evidence_entry")
			continue
		}
		entries = append(entries, e)
	}
	doc.Texts, doc.UploadedVersions, doc.EvidenceEntries = texts, versions, entries
	for _, t := range tenders {
		kinds := make([]string, 0, len(counts[t]))
		for k := range counts[t] {
			kinds = append(kinds, k)
		}
		slices.Sort(kinds)
		for _, k := range kinds {
			doc.Withheld = append(doc.Withheld, exportWithheld{TenderID: t, Kind: k, Count: counts[t][k], Withheld: true})
		}
	}
	return doc, nil
}

// seal encrypts the document under a data key of the tenant, and writes the wrapped key ahead of the ciphertext, because
// the bucket keeps no metadata the download can read back: a 4-byte length, the wrapped key, the sealed document. It also
// returns the plain document, whose size and hash the request row keeps (§7.2.19).
func (j *SubjectAccess) seal(ctx context.Context, req lifecycle.PrivacyRequest, doc exportDocument) (body, plain []byte, err error) {
	plain, err = json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	key, err := j.d.RecordKeys.RecordsDataKey(ctx, req.TenantID, exportKeyTable, req.ID)
	if err != nil {
		return nil, nil, err
	}
	defer key.Close()
	wrapped := key.Wrapped()
	sealed, err := envelope.SealAll(key, plain)
	if err != nil {
		return nil, nil, err
	}
	body = binary.BigEndian.AppendUint32(nil, uint32(len(wrapped))) //nolint:gosec // a wrapped key is a few hundred bytes
	body = append(body, wrapped...)
	return append(body, sealed...), plain, nil
}

func (j *SubjectAccess) put(ctx context.Context, key string, body []byte) error {
	id, err := j.d.Objects.StartUpload(ctx, key, nil)
	if err != nil {
		return err
	}
	if err := j.d.Objects.UploadPart(ctx, key, id, 1, body); err != nil {
		return err
	}
	_, err = j.d.Objects.CompleteUpload(ctx, key, id)
	return err
}

// SubjectExportDeps are what the export download needs.
type SubjectExportDeps struct {
	Tx         port.Transactor
	Store      portlc.PrivacyStore
	RecordKeys port.RecordKeys
	Objects    port.ObjectStore
	// Now is the clock of the expiry check; zero reads the host clock.
	Now func() time.Time
	// Metrics counts a tampered object read; nil counts nothing.
	Metrics port.Metrics
}

// SubjectExports streams the decrypted export of a completed subject access request (§5.2.1.13.5).
type SubjectExports struct{ d SubjectExportDeps }

func NewSubjectExports(d SubjectExportDeps) *SubjectExports {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &SubjectExports{d: d}
}

// Download answers the JSON document. A request that is unknown, of the other kind, not yet completed or expired answers
// PRIVACY_REQUEST_NOT_FOUND, and an object or key the peers cannot give answers their unavailable codes. Only the admin who
// filed the request may download, because the export was withheld by that admin's grants (§19.5 step 7).
func (e *SubjectExports) Download(ctx context.Context, id identity.Identity, requestID uuid.UUID) ([]byte, error) {
	if !id.IsTenantAdmin() {
		return nil, errcode.New(errcode.RoleInsufficient, "")
	}
	var req lifecycle.PrivacyRequest
	err := e.d.Tx.RunInTenantTx(ctx, id.TenantID, func(ctx context.Context) error {
		var err error
		req, err = e.d.Store.PrivacyRequest(ctx, id.TenantID, requestID)
		return err
	})
	if errors.Is(err, lifecycle.ErrNotFound) {
		return nil, errcode.New(errcode.PrivacyRequestNotFound, "")
	}
	if err != nil {
		return nil, err
	}
	if req.Kind != lifecycle.PrivacyKindSubjectAccess || req.State != lifecycle.PrivacyCompleted || req.ExportObjectKey == nil {
		return nil, errcode.New(errcode.PrivacyRequestNotFound, "")
	}
	if req.ExportExpiresAt != nil && !e.d.Now().Before(*req.ExportExpiresAt) {
		return nil, errcode.New(errcode.PrivacyRequestNotFound, "")
	}
	if id.UserID != req.RequestedBy {
		return nil, errcode.New(errcode.RoleInsufficient, "")
	}
	r, err := e.d.Objects.Get(ctx, *req.ExportObjectKey, "")
	if errors.Is(err, port.ErrObjectMissing) {
		return nil, errcode.New(errcode.PrivacyRequestNotFound, "")
	}
	if err != nil {
		return nil, errcode.New(errcode.ObjectStoreUnavailable, "")
	}
	defer func() { _ = r.Close() }()
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, errcode.New(errcode.ObjectStoreUnavailable, "")
	}
	if len(body) < 4 || int(binary.BigEndian.Uint32(body)) > len(body)-4 {
		return nil, e.damaged(fmt.Errorf("the object is too short to hold its wrapped key: %w", envelope.ErrTampered))
	}
	n := int(binary.BigEndian.Uint32(body))
	wrapped, sealed := string(body[4:4+n]), body[4+n:]
	key, err := e.d.RecordKeys.UnwrapRecordsDataKey(ctx, id.TenantID, exportKeyTable, requestID, wrapped)
	if err != nil {
		// The key port gives a refused call its own code, 500, which stands (§16.16 rule 5).
		if _, coded := errcode.As(err); coded {
			return nil, fmt.Errorf("subject access export: %w", err)
		}
		return nil, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	defer key.Close()
	if req.ExportPlainSize == nil || req.ExportPlainHash == nil {
		return nil, errors.New("subject access export: the request keeps no size or hash for its export")
	}
	plain, err := io.ReadAll(envelope.NewDecryptReader(key, *req.ExportPlainSize, bytes.NewReader(sealed)))
	if err == nil {
		if sum := sha256.Sum256(plain); hex.EncodeToString(sum[:]) != *req.ExportPlainHash {
			err = envelope.ErrTampered
		}
	}
	if err != nil {
		return nil, e.damaged(err)
	}
	return plain, nil
}

// damaged answers a failed read of the export: a tampered object is counted and answers 503 (§16.16 rule 5).
func (e *SubjectExports) damaged(err error) error {
	if errors.Is(port.CountTampered(e.d.Metrics, err), envelope.ErrTampered) {
		return errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	return fmt.Errorf("subject access export: %w", err)
}
