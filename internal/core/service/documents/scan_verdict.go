package documents

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	scanJob       = "document_scan"
	scanEventType = "DocumentScanCompleted"
)

// ScanVerdicts applies the answers of the Document Scan Service to files (LLD §7.2.22 steps 6 to 9), whether the event
// or a status read brought them. Prepare runs outside a transaction and Apply inside the caller's.
type ScanVerdicts struct {
	tx          port.Transactor
	store       portdoc.ScanStore
	tenders     portlc.TenderAccess
	hooks       portdoc.AuthoringHooks
	evidence    port.EvidenceLog
	outbox      port.Outbox
	metrics     port.Metrics
	log         port.Logger
	maxAttempts int
	files       portdoc.FileStore
	fileHooks   portdoc.FileHooks
	// job is the system actor of the entries a verdict appends.
	job string
}

// WithFiles adds the Deliverable file versions of §7.3.7, whose moves, evidence and notices the Authoring module writes.
func (s *ScanVerdicts) WithFiles(f portdoc.FileStore, h portdoc.FileHooks) *ScanVerdicts {
	s.files, s.fileHooks = f, h
	return s
}

func NewScanVerdicts(tx port.Transactor, store portdoc.ScanStore, tenders portlc.TenderAccess, ev port.EvidenceLog,
	out port.Outbox, m port.Metrics, log port.Logger, maxAttempts int,
) *ScanVerdicts {
	return &ScanVerdicts{tx: tx, store: store, tenders: tenders, evidence: ev, outbox: out, metrics: m, log: log, maxAttempts: maxAttempts, job: scanJob}
}

// WithAuthoring names the required-document check a blocked Tender version runs (§7.2.20).
func (s *ScanVerdicts) WithAuthoring(h portdoc.AuthoringHooks) *ScanVerdicts {
	s.hooks = h
	return s
}

// ScanAnswer is a completed answer as the documentscan queue carries it.
type ScanAnswer struct {
	RequestID       uuid.UUID `json:"request_id"`
	ObjectKey       string    `json:"object_key"`
	ObjectVersionID string    `json:"object_version_id"`
	SHA256          string    `json:"sha256"`
	Verdict         string    `json:"verdict"`
	Reason          string    `json:"reason"`
	Threats         []string  `json:"threats"`
	Engine          string    `json:"engine"`
	ScannedAt       time.Time `json:"scanned_at"`
}

// Parse answers false for a verdict outside the closed set, or an answer that names no request.
func (a ScanAnswer) Parse() (documents.ScanVerdict, bool) {
	state := documents.ScanState(a.Verdict)
	switch state {
	case documents.ScanClean, documents.ScanInfected, documents.ScanUnscannable, documents.ScanFailed:
	case documents.ScanPending:
		return documents.ScanVerdict{}, false
	default:
		return documents.ScanVerdict{}, false
	}
	return documents.ScanVerdict{
		RequestID: a.RequestID, ObjectKey: a.ObjectKey, ObjectVersionID: a.ObjectVersionID, SHA256: a.SHA256, State: state,
		Reason: a.Reason, Threats: a.Threats, Engine: a.Engine, ScannedAt: a.ScannedAt,
	}, a.RequestID != uuid.Nil
}

// PreparedVerdict is what Prepare read for Apply.
type PreparedVerdict struct {
	verdict  documents.ScanVerdict
	request  documents.ScanRequestRecord
	known    bool
	required profile.RequiredDocumentsInput
	check    bool
	notice   authoring.FileNotice
}

// refiledRuns bounds the runs of work whose held handover is filed under it. A handover is filed once, so the second
// run sees the Tender.
const refiledRuns = 3

// errRefiled rolls back a transaction that read a version before a decision filed its handover, so it runs again with
// that Tender locked (LLD §7.2.19 step 5, §7.2.22 step 7, §7.2.23 step 6).
var errRefiled = errors.New("the handover was filed after it was read")

func rerunRefiled(run func() error) (err error) {
	for range refiledRuns {
		if err = run(); !errors.Is(err, errRefiled) {
			break
		}
	}
	return err
}

// Resolve applies one answer in a transaction of its own.
func (s *ScanVerdicts) Resolve(ctx context.Context, tenantID uuid.UUID, v documents.ScanVerdict) error {
	return rerunRefiled(func() error {
		p, err := s.Prepare(ctx, tenantID, v)
		if err != nil {
			return err
		}
		return s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error { return s.Apply(ctx, tenantID, p) })
	})
}

// Prepare finds the request the answer names. An infected answer is spread here, one transaction per Tender, because it
// reaches every file with the same bytes (§7.2.22 step 9). Apply then records it, so a stopped run is finished by the
// redelivery. Any other blocking answer reads what the required-document check needs.
func (s *ScanVerdicts) Prepare(ctx context.Context, tenantID uuid.UUID, v documents.ScanVerdict) (PreparedVerdict, error) {
	p := PreparedVerdict{verdict: v}
	var regime *string
	err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		r, err := s.store.ScanRequest(ctx, tenantID, v.RequestID)
		if errors.Is(err, documents.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p.request, p.known = r, r.Matches(v)
		if !p.known || v.State == documents.ScanClean || v.State == documents.ScanInfected || r.TargetKind != documents.TargetDocumentVersion {
			return nil
		}
		doc, err := s.store.Get(ctx, tenantID, r.TargetID)
		if errors.Is(err, documents.ErrNotFound) || (err == nil && doc.TenderID == nil) {
			return nil
		}
		if err != nil {
			return err
		}
		t, err := s.tenders.Lock(ctx, tenantID, *doc.TenderID)
		regime = t.Regime
		return err
	})
	if err != nil || !p.known {
		return p, err
	}
	if v.State == documents.ScanInfected {
		return p, s.spread(ctx, tenantID, p.request.ContentHash, v)
	}
	if p.request.TargetKind == documents.TargetContentVersion && v.State != documents.ScanClean {
		p.notice = s.prepareSharers(ctx, tenantID, p.request.TargetID)
	}
	if regime != nil {
		p.required, p.check = s.prepareRequired(ctx, tenantID, regime)
	}
	return p, nil
}

// prepareRequired reads the gap descriptions. When the profile or the key service cannot answer, the verdict applies
// without the check, so the file still closes (§7.2.22 step 8).
func (s *ScanVerdicts) prepareRequired(ctx context.Context, tenantID uuid.UUID, regime *string) (profile.RequiredDocumentsInput, bool) {
	if s.hooks == nil {
		return profile.RequiredDocumentsInput{}, false
	}
	in, err := s.hooks.PrepareRequiredDocuments(ctx, tenantID, regime)
	if err != nil {
		s.log.Warn("the required-document check of a blocked file was left to its next run", map[string]any{
			"tenant_id": tenantID.String(), "error": err.Error(),
		})
		return in, false
	}
	return in, true
}

// Apply writes a prepared answer in the caller's transaction. An answer that matches nothing changes nothing and is
// counted (§7.2.22 step 6). A version filed meanwhile fails it, so the queue redelivers the answer and Resolve runs again.
func (s *ScanVerdicts) Apply(ctx context.Context, tenantID uuid.UUID, p PreparedVerdict) error {
	if !p.known {
		s.unmatched(tenantID, p.verdict)
		return nil
	}
	if p.verdict.State != documents.ScanInfected {
		var err error
		if p.request.TargetKind == documents.TargetContentVersion {
			err = s.applyContent(ctx, tenantID, p)
		} else {
			err = s.applyDocument(ctx, tenantID, p)
		}
		if errors.Is(err, errStaleVerdict) {
			s.unmatched(tenantID, p.verdict)
			return nil
		}
		if err != nil {
			return err
		}
	}
	s.metrics.ScanVerdict(string(p.verdict.State))
	return s.store.RecordScanVerdict(ctx, tenantID, p.request.RequestID, p.verdict.State, p.verdict.Reason)
}

// errStaleVerdict is an answer to a request that is no longer the latest of a pending file.
var errStaleVerdict = errors.New("the scan answer no longer applies")

func (s *ScanVerdicts) unmatched(tenantID uuid.UUID, v documents.ScanVerdict) {
	s.metrics.InboundUnmatched(scanEventType)
	s.log.Warn("a scan answer matches no file", map[string]any{"tenant_id": tenantID.String(), "request_id": v.RequestID.String()})
}

// applyDocument locks the Tender, then the version, and applies the answer to every version that shares its object
// (§7.2.22 step 7).
func (s *ScanVerdicts) applyDocument(ctx context.Context, tenantID uuid.UUID, p PreparedVerdict) error {
	v, err := s.store.Get(ctx, tenantID, p.request.TargetID)
	if errors.Is(err, documents.ErrNotFound) {
		return errStaleVerdict
	}
	if err != nil {
		return err
	}
	var t lifecycle.Tender
	if v.TenderID != nil {
		if t, err = s.tenders.Lock(ctx, tenantID, *v.TenderID); err != nil {
			return err
		}
	}
	locked := v.TenderID
	if v, err = s.store.GetForUpdate(ctx, tenantID, v.ID); err != nil {
		return err
	}
	if !sameTender(v.TenderID, locked) {
		return errRefiled
	}
	if v.ScanState != documents.ScanPending || v.ScanRequestID == nil || *v.ScanRequestID != p.verdict.RequestID {
		return errStaleVerdict
	}
	reason := p.verdict.QuarantineReason()
	if p.verdict.Retried() {
		if v.ScanRequestedAt == nil {
			return errStaleVerdict
		}
		n, err := s.store.EndScanAttempt(ctx, tenantID, v.ID, p.verdict.RequestID, true)
		if err != nil || n < s.maxAttempts {
			return err
		}
	}
	sharers, err := s.store.LockPendingSharers(ctx, tenantID, v.ObjectKey)
	if err != nil {
		return err
	}
	for _, o := range sharers {
		if p.verdict.State == documents.ScanClean {
			if err := s.store.MarkScanClean(ctx, tenantID, o.ID, p.verdict.Engine); err != nil {
				return err
			}
			continue
		}
		if err := s.block(ctx, t, o, portdoc.Block{State: p.verdict.State, Reason: reason, Engine: p.verdict.Engine}); err != nil {
			return err
		}
	}
	if p.check && v.TenderID != nil && p.verdict.State != documents.ScanClean {
		return s.hooks.CheckRequiredDocuments(ctx, scanIdentity(tenantID), *v.TenderID, p.required)
	}
	return nil
}

// BlockMissing blocks a pending version whose staging object the storage says is missing, with every version sharing
// its object. No request was made, so none is recorded (§7.2.22 step 3).
func (s *ScanVerdicts) BlockMissing(ctx context.Context, target documents.Version) error {
	tenantID, versionID := target.TenantID, target.ID
	if target.File {
		return s.blockMissingFile(ctx, tenantID, versionID)
	}
	return rerunRefiled(func() error { return s.blockMissing(ctx, tenantID, versionID) })
}

func (s *ScanVerdicts) blockMissing(ctx context.Context, tenantID, versionID uuid.UUID) error {
	var regime *string
	err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		v, err := s.store.Get(ctx, tenantID, versionID)
		if err != nil || v.TenderID == nil {
			return err
		}
		t, err := s.tenders.Lock(ctx, tenantID, *v.TenderID)
		regime = t.Regime
		return err
	})
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var required profile.RequiredDocumentsInput
	check := false
	if regime != nil {
		required, check = s.prepareRequired(ctx, tenantID, regime)
	}
	blocked := false
	err = s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		blocked = false
		v, err := s.store.Get(ctx, tenantID, versionID)
		if err != nil {
			return err
		}
		var t lifecycle.Tender
		if v.TenderID != nil {
			if t, err = s.tenders.Lock(ctx, tenantID, *v.TenderID); err != nil {
				return err
			}
		}
		locked := v.TenderID
		if v, err = s.store.GetForUpdate(ctx, tenantID, versionID); err != nil {
			return err
		}
		if !sameTender(v.TenderID, locked) {
			return errRefiled
		}
		if v.ScanState != documents.ScanPending || v.ScanRequestedAt != nil {
			return nil
		}
		sharers, err := s.store.LockPendingSharers(ctx, tenantID, v.ObjectKey)
		if err != nil {
			return err
		}
		for _, o := range sharers {
			if err := s.block(ctx, t, o, portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonObjectMissing}); err != nil {
				return err
			}
		}
		blocked = true
		if check && v.TenderID != nil {
			return s.hooks.CheckRequiredDocuments(ctx, scanIdentity(tenantID), *v.TenderID, required)
		}
		return nil
	})
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err == nil && blocked {
		s.metrics.ScanVerdict(string(documents.ScanFailed))
	}
	return err
}

// applyContent applies an answer to every version that shares the staged object of a Deliverable file. A clean one
// stays pending until the encryption job has stored its object (§7.3.7 steps 11 to 13).
func (s *ScanVerdicts) applyContent(ctx context.Context, tenantID uuid.UUID, p PreparedVerdict) error {
	v, sharers, err := s.lockFile(ctx, tenantID, p.request.TargetID)
	if err != nil {
		if errors.Is(err, documents.ErrNotFound) {
			return errStaleVerdict
		}
		return err
	}
	if v.ScanClearedAt != nil || v.ScanRequestID == nil || *v.ScanRequestID != p.verdict.RequestID {
		return errStaleVerdict
	}
	if p.verdict.Retried() {
		if v.ScanRequestedAt == nil {
			return errStaleVerdict
		}
		n, err := s.files.EndScanAttempt(ctx, tenantID, v.ID, p.verdict.RequestID, true)
		if err != nil || n < s.maxAttempts {
			return err
		}
	}
	if p.verdict.State == documents.ScanClean {
		for _, o := range sharers {
			if err := s.files.MarkScanClean(ctx, tenantID, o.ID, p.verdict.Engine); err != nil {
				return err
			}
		}
		return nil
	}
	return blockFiles(ctx, s.files, s.fileHooks, *v.TenderID, sharers,
		portdoc.Block{State: p.verdict.State, Reason: p.verdict.QuarantineReason(), Engine: p.verdict.Engine}, p.notice)
}

// lockFile locks the Tender, the Deliverable and Section and then the pending versions that share the file's object. It
// answers ErrNotFound when the named version is no longer pending.
func (s *ScanVerdicts) lockFile(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, []documents.Version, error) {
	return lockFile(ctx, s.files, s.fileHooks, s.tenders, tenantID, versionID)
}

func lockFile(ctx context.Context, files portdoc.FileStore, hooks portdoc.FileHooks, tenders portlc.TenderAccess,
	tenantID, versionID uuid.UUID,
) (documents.Version, []documents.Version, error) {
	v, err := files.Get(ctx, tenantID, versionID)
	if err != nil {
		return v, nil, err
	}
	if _, err := tenders.Lock(ctx, tenantID, *v.TenderID); err != nil {
		return v, nil, err
	}
	if err := hooks.LockFiles(ctx, tenantID, *v.TenderID, []uuid.UUID{v.ID}); err != nil {
		return v, nil, err
	}
	sharers, err := files.LockPendingSharers(ctx, tenantID, v.ObjectKey)
	if err != nil {
		return v, nil, err
	}
	for _, o := range sharers {
		if o.ID == versionID {
			return o, sharers, nil
		}
	}
	return v, nil, documents.ErrNotFound
}

// blockFiles writes a blocking answer on pending versions of one Tender and lets the Authoring module record it.
func blockFiles(ctx context.Context, files portdoc.FileStore, hooks portdoc.FileHooks, tenderID uuid.UUID,
	versions []documents.Version, b portdoc.Block, notice authoring.FileNotice,
) error {
	ids := make([]uuid.UUID, len(versions))
	for i, v := range versions {
		if err := files.Block(ctx, v.TenantID, v.ID, b); err != nil {
			return err
		}
		ids[i] = v.ID
	}
	return hooks.FilesBlocked(ctx, versions[0].TenantID, tenderID, ids, nil, b.Reason, notice)
}

func (s *ScanVerdicts) blockMissingFile(ctx context.Context, tenantID, versionID uuid.UUID) error {
	notice := s.prepareSharers(ctx, tenantID, versionID)
	blocked := false
	err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		blocked = false
		v, sharers, err := s.lockFile(ctx, tenantID, versionID)
		if err != nil || v.ScanClearedAt != nil || v.ScanRequestedAt != nil {
			return err
		}
		blocked = true
		return blockFiles(ctx, s.files, s.fileHooks, *v.TenderID, sharers,
			portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonObjectMissing}, notice)
	})
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err == nil && blocked {
		s.metrics.ScanVerdict(string(documents.ScanFailed))
	}
	return err
}

// prepareSharers reads the notices of the versions sharing one file's object. When they cannot be read the verdict
// applies with none, so the file still closes.
func (s *ScanVerdicts) prepareSharers(ctx context.Context, tenantID, versionID uuid.UUID) authoring.FileNotice {
	notice, err := prepareSharers(ctx, s.tx, s.files, s.fileHooks, tenantID, versionID)
	if err != nil {
		s.log.Warn("the notice of a file's verdict was not read", map[string]any{
			"tenant_id": tenantID.String(), "content_version_id": versionID.String(), "error": err.Error(),
		})
	}
	return notice
}

func prepareSharers(ctx context.Context, tx port.Transactor, files portdoc.FileStore, hooks portdoc.FileHooks,
	tenantID, versionID uuid.UUID,
) (authoring.FileNotice, error) {
	var v documents.Version
	var ids []uuid.UUID
	err := tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		if v, err = files.Get(ctx, tenantID, versionID); err != nil {
			return err
		}
		sharers, err := files.LockPendingSharers(ctx, tenantID, v.ObjectKey)
		ids = ids[:0]
		for _, o := range sharers {
			ids = append(ids, o.ID)
		}
		return err
	})
	if err != nil || len(ids) == 0 {
		return authoring.FileNotice{}, err
	}
	return hooks.PrepareFiles(ctx, tenantID, *v.TenderID, ids)
}

// spread makes every file of the tenant with these bytes infected, in Tender id order, until the selection is empty.
func (s *ScanVerdicts) spread(ctx context.Context, tenantID uuid.UUID, hash string, v documents.ScanVerdict) error {
	b := portdoc.Block{State: documents.ScanInfected, Reason: documents.ReasonMalwareFound, Threats: v.StoredThreats(), Engine: v.Engine}
	for {
		var refs []portdoc.ContentRef
		if err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
			var err error
			refs, err = s.store.UninfectedContent(ctx, tenantID, hash)
			return err
		}); err != nil || len(refs) == 0 {
			return err
		}
		changed := 0
		for from := 0; from < len(refs); {
			to := from + 1
			for to < len(refs) && sameTender(refs[to].TenderID, refs[from].TenderID) {
				to++
			}
			n, err := s.infect(ctx, tenantID, refs[from].TenderID, refs[from:to], b)
			if err != nil {
				return err
			}
			changed, from = changed+n, to
		}
		if changed == 0 {
			return fmt.Errorf("an infected answer could not change %d files", len(refs))
		}
	}
}

func sameTender(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// infect changes the files of one Tender, or those of none, in one transaction.
func (s *ScanVerdicts) infect(ctx context.Context, tenantID uuid.UUID, tenderID *uuid.UUID, refs []portdoc.ContentRef, b portdoc.Block) (int, error) {
	var required profile.RequiredDocumentsInput
	check := false
	if tenderID != nil && s.hooks != nil {
		var regime *string
		if err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
			t, err := s.tenders.Lock(ctx, tenantID, *tenderID)
			regime = t.Regime
			return err
		}); err != nil {
			return 0, err
		}
		if regime != nil {
			required, check = s.prepareRequired(ctx, tenantID, regime)
		}
	}
	var files []uuid.UUID
	for _, ref := range refs {
		if ref.Kind == documents.TargetContentVersion {
			files = append(files, ref.ID)
		}
	}
	var notice authoring.FileNotice
	if len(files) > 0 {
		var err error
		// An unread notice blocks the files all the same, so they close.
		if notice, err = s.fileHooks.PrepareFiles(ctx, tenantID, *tenderID, files); err != nil {
			s.log.Warn("the notice of a late verdict was not read", map[string]any{"tenant_id": tenantID.String(), "error": err.Error()})
		}
	}
	changed := 0
	err := s.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		changed = 0
		var t lifecycle.Tender
		if tenderID != nil {
			var err error
			if t, err = s.tenders.Lock(ctx, tenantID, *tenderID); err != nil {
				return err
			}
		}
		documentsChanged := false
		if len(files) > 0 {
			n, err := s.infectFiles(ctx, tenantID, *tenderID, files, b, notice)
			if err != nil {
				return err
			}
			changed += n
		}
		for _, ref := range refs {
			if ref.Kind == documents.TargetContentVersion {
				continue
			}
			v, err := s.store.GetForUpdate(ctx, tenantID, ref.ID)
			if err != nil {
				return err
			}
			// Filed under a Tender or purged since the selection: the next selection finds it where it now is.
			if v.ScanState == documents.ScanInfected || v.PurgedAt != nil || !sameTender(v.TenderID, tenderID) {
				changed++
				continue
			}
			if err := s.block(ctx, t, v, b); err != nil {
				return err
			}
			if err := s.withdraw(ctx, v); err != nil {
				return err
			}
			changed, documentsChanged = changed+1, true
		}
		if check && documentsChanged {
			return s.hooks.CheckRequiredDocuments(ctx, scanIdentity(tenantID), *tenderID, required)
		}
		return nil
	})
	return changed, err
}

// infectFiles blocks the Deliverable files of one Tender in the caller's transaction. A file that was clean is late: it
// voids the artifact of its Deliverable (§7.3.7 step 13).
func (s *ScanVerdicts) infectFiles(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID, b portdoc.Block,
	notice authoring.FileNotice,
) (int, error) {
	if err := s.fileHooks.LockFiles(ctx, tenantID, tenderID, ids); err != nil {
		return 0, err
	}
	var blocked, late []uuid.UUID
	for _, id := range ids {
		v, err := s.files.GetForUpdate(ctx, tenantID, id)
		if err != nil {
			return 0, err
		}
		if v.ScanState == documents.ScanInfected {
			continue
		}
		if v.ScanState == documents.ScanClean {
			late = append(late, id)
		}
		if err := s.files.Block(ctx, tenantID, id, b); err != nil {
			return 0, err
		}
		blocked = append(blocked, id)
	}
	if len(blocked) == 0 {
		return len(ids), nil
	}
	return len(ids), s.fileHooks.FilesBlocked(ctx, tenantID, tenderID, blocked, late, b.Reason, notice)
}

// block quarantines one locked document version, appends its move and tells the uploader. A version on a held handover
// enqueues nothing (§7.2.22 step 8).
func (s *ScanVerdicts) block(ctx context.Context, t lifecycle.Tender, v documents.Version, b portdoc.Block) error {
	out, err := s.store.BlockVersion(ctx, v.TenantID, v.ID, b)
	if errors.Is(err, documents.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	chain := out.TenantID
	if out.TenderID != nil {
		chain = *out.TenderID
	}
	if _, err := s.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: out.TenantID, ChainKey: chain, OccurredAt: time.Now().UTC(), EntryType: documents.EntryIngestMoved,
		Actor: evidence.JobActor(s.job), Payload: map[string]any{
			"document_version_id": out.ID, "from_state": string(v.IngestState), "to_state": string(out.IngestState),
		},
	}); err != nil {
		return err
	}
	return enqueueQuarantined(ctx, s.store, s.outbox, t, out, b.Reason)
}

type uploaderReader interface {
	Uploader(ctx context.Context, tenantID, chainKey, versionID uuid.UUID) (*uuid.UUID, error)
}

// enqueueQuarantined sends TenderDocumentQuarantined for one quarantined version with the recipients of §7.2.22 step 8.
// A version on a held handover enqueues nothing.
func enqueueQuarantined(ctx context.Context, uploaders uploaderReader, out port.Outbox, t lifecycle.Tender, v documents.Version, reason string) error {
	if v.TenderID == nil && v.HandoverID != nil {
		return nil
	}
	chain := v.TenantID
	if v.TenderID != nil {
		chain = *v.TenderID
	}
	recipients := []map[string]any{}
	uploader, err := uploaders.Uploader(ctx, v.TenantID, chain, v.ID)
	if err != nil {
		return err
	}
	// The Tender Admins are addressed by role (§17). A restricted Tender names no user without a checked grant.
	if uploader != nil && !t.Restricted {
		recipients = append(recipients, map[string]any{"kind": "user", "id": *uploader})
	}
	payload := map[string]any{
		"document_id": v.DocumentID, "document_version_id": v.ID, "failure_count": v.IngestFailures, "reason": reason,
		"recipients": recipients,
	}
	if v.TenderID != nil {
		payload["tender_id"] = *v.TenderID
	}
	return out.Enqueue(ctx, port.Event{
		Type: documents.EventDocumentQuarantined, TenantID: v.TenantID, OrderingKey: chain, Subject: chain.String(), Payload: payload,
	})
}

// withdraw tells ingestion to drop an announced version that turned out infected (§7.2.22 step 9).
func (s *ScanVerdicts) withdraw(ctx context.Context, v documents.Version) error {
	switch {
	case v.AnnouncedAt == nil || v.DeletedAt != nil:
		return nil
	case v.TenderID != nil:
		return s.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentDeleted, TenantID: v.TenantID, OrderingKey: *v.TenderID, Subject: v.TenderID.String(),
			Payload: map[string]any{
				"tender_id": *v.TenderID, "document_id": v.DocumentID, "document_version_id": v.ID, "deleted_reason": documents.ReasonMalwareFound,
			},
		})
	case v.IsLibraryItem():
		return s.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentPurged, TenantID: v.TenantID, OrderingKey: v.TenantID, Subject: v.TenantID.String(),
			Payload: documents.PurgedEvent(v),
		})
	}
	return nil
}

func scanIdentity(tenantID uuid.UUID) identity.Identity {
	return identity.Identity{TenantID: tenantID, System: true, RequestID: scanJob}
}
