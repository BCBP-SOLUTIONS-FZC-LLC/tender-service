package commercial

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/filecontent"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultHandoff = "pricing_handoff"
	// handoffTable is the row kind a package's data key is bound to (LLD §3.10).
	handoffTable = "pricing_handoff"
)

type PricingDeps struct {
	Tx        port.Transactor
	Store     portcomm.PricingStore
	Documents portcomm.PricingDocuments
	Cited     portcomm.VersionLocks
	Keys      portcomm.KeyVersions
	// RecordKeys seals and opens the packages.
	RecordKeys port.RecordKeys
	Objects    port.ObjectStore
	Tenders    portlc.TenderAccess
	Evidence   port.EvidenceLog
	Writes     *write.Runner
	// Lease is how long a keyed create holds its key row before another request may take it over.
	Lease time.Duration
}

// Pricing sends pricing packages to the estimator and records the priced results (§7.6.7, §7.6.8).
type Pricing struct {
	d     PricingDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewPricing(d PricingDeps) *Pricing {
	return &Pricing{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// NewHandoff is a creation request (§5.2.6.3.1).
type NewHandoff struct {
	BoQVersionID              uuid.UUID
	ResourceEstimateVersionID *uuid.UUID
}

// PricingStatus is the answer of the status route (§5.2.6.3.5).
type PricingStatus struct {
	HasHandoff      bool
	Stale           bool
	LatestHandoffID *uuid.UUID
	Items           []portcomm.StalePrice
	LatestChangeAt  *time.Time
	DecisionID      *uuid.UUID
	Superseded      bool
}

// List reads a page of the Tender's hand-offs, latest first, and reports whether more follow.
func (p *Pricing) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, after *portcomm.HandoffCursor, limit int) ([]commercial.Handoff, bool, error) {
	if _, err := p.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	page, err := p.d.Store.ListHandoffs(ctx, id.TenantID, tenderID, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	more := len(page) > limit
	if more {
		page = page[:limit]
	}
	return page, more, nil
}

// Get reads one hand-off. A packed version the scan has blocked since closes it (§7.6.7 step 6).
func (p *Pricing) Get(ctx context.Context, id identity.Identity, tenderID, handoffID uuid.UUID) (commercial.Handoff, error) {
	if _, err := p.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.Handoff{}, err
	}
	h, err := p.read(ctx, id.TenantID, tenderID, handoffID)
	if err != nil {
		return commercial.Handoff{}, err
	}
	if err := p.unblocked(ctx, h); err != nil {
		return commercial.Handoff{}, err
	}
	return h, nil
}

// Content opens the package of a hand-off, decrypted and checked, its first bytes already read (§5.2.6.3.6).
func (p *Pricing) Content(ctx context.Context, id identity.Identity, tenderID, handoffID uuid.UUID) (commercial.Handoff, io.ReadCloser, error) {
	h, err := p.Get(ctx, id, tenderID, handoffID)
	if err != nil {
		return commercial.Handoff{}, nil, err
	}
	info, err := p.d.Objects.Head(ctx, h.BundleObjectKey)
	if err != nil {
		return commercial.Handoff{}, nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	body, err := filecontent.OpenWith(ctx, p.d.Objects, p.d.RecordKeys.UnwrapRecordsDataKey, handoffTable, envelope.StoredFile{
		TenantID: h.TenantID, ObjectKey: h.BundleObjectKey, ObjectVersionID: info.VersionID, WrappedKey: info.Metadata[metaWrappedKey],
		BoundRowID: h.ID, Size: h.BundleSizeBytes, SHA256: h.BundleHash,
	})
	if err == nil {
		body, err = envelope.Primed(body)
	}
	var coded *errcode.Error
	switch {
	case errors.As(err, &coded):
		return commercial.Handoff{}, nil, err
	case errors.Is(err, envelope.ErrTampered):
		return commercial.Handoff{}, nil, errcode.Wrap(errcode.InternalError, "", err)
	case err != nil:
		return commercial.Handoff{}, nil, errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return h, body, nil
}

func (p *Pricing) unblocked(ctx context.Context, h commercial.Handoff) error {
	for _, id := range h.BundleVersionIDs {
		v, err := p.d.Documents.Get(ctx, h.TenantID, id)
		if err != nil {
			return err
		}
		if v.ScanState.Blocked() {
			return errcode.New(errcode.DocumentBlocked, "")
		}
	}
	return nil
}

// Status compares the latest hand-off with the selected vendor prices (§7.6.8). The flags are computed at read time and
// block nothing.
func (p *Pricing) Status(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (PricingStatus, error) {
	if _, err := p.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return PricingStatus{}, err
	}
	flags, err := p.d.Store.ReadPricingFlags(ctx, id.TenantID, tenderID)
	if err != nil {
		return PricingStatus{}, err
	}
	decision, sealedAt, err := p.d.Store.CurrentPriceDecision(ctx, id.TenantID, tenderID)
	if err != nil {
		return PricingStatus{}, err
	}
	items := flags.Stale(sealedAt)
	if items == nil {
		items = []portcomm.StalePrice{}
	}
	return PricingStatus{
		HasHandoff: flags.HasHandoff, Stale: len(items) > 0, LatestHandoffID: flags.LatestHandoffID, Items: items,
		LatestChangeAt: flags.LatestChange, DecisionID: decision, Superseded: flags.Superseded(sealedAt),
	}, nil
}

// Flags and LatestReturned are the Sealing module's reads (portcomm.PricingReads).
func (p *Pricing) Flags(ctx context.Context, tenantID, tenderID uuid.UUID) (commercial.PricingFlags, error) {
	return p.d.Store.ReadPricingFlags(ctx, tenantID, tenderID)
}

func (p *Pricing) LatestReturned(ctx context.Context, tenantID, tenderID uuid.UUID) (*commercial.Handoff, error) {
	return p.d.Store.LatestReturnedHandoff(ctx, tenantID, tenderID)
}

var _ portcomm.PricingReads = (*Pricing)(nil)

// Create assembles the pricing package, stores it and records the hand-off. The key row is claimed first with a lease, the
// package is stored outside any transaction, and the effect transaction inserts the row, appends the evidence entry and
// completes the key (§7.6.7 steps 3 to 5, §10.3 rule 5). A package stored for a request that then fails stays in the bucket;
// a retry that takes the key over keeps the hand-off id and so overwrites it.
func (p *Pricing) Create(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in NewHandoff) (commercial.Handoff, bool, error) {
	if key == nil {
		return commercial.Handoff{}, false, errcode.New(errcode.IdempotencyKeyRequired, "")
	}
	if res, done, err := p.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return commercial.Handoff{}, false, err
		}
		if _, err := p.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
			return commercial.Handoff{}, false, err
		}
		got, err := p.read(ctx, id.TenantID, tenderID, res.ID)
		return got, true, err
	}
	if err := p.writable(ctx, id, tenderID); err != nil {
		return commercial.Handoff{}, false, err
	}
	kti, err := p.d.Keys.LatestKeyVersion(ctx, id.TenantID, tenderID)
	if errors.Is(err, documents.ErrNotFound) {
		return commercial.Handoff{}, false, errcode.New(errcode.PricingInputMissing, "")
	}
	if err != nil {
		return commercial.Handoff{}, false, err
	}
	boq, err := p.filed(ctx, id.TenantID, tenderID, in.BoQVersionID, "boq_document_version_id")
	if err != nil {
		return commercial.Handoff{}, false, err
	}
	var estimate *documents.Version
	if in.ResourceEstimateVersionID != nil {
		v, err := p.filed(ctx, id.TenantID, tenderID, *in.ResourceEstimateVersionID, "resource_estimate_document_version_id")
		if err != nil {
			return commercial.Handoff{}, false, err
		}
		estimate = &v
	}
	handoffID := p.newID()
	if lapsed, ok, err := p.d.Writes.LapsedActsOn(ctx, id.TenantID, key, resultHandoff); err != nil {
		return commercial.Handoff{}, false, err
	} else if ok {
		handoffID = lapsed
	}

	h := commercial.Handoff{
		ID: handoffID, TenantID: id.TenantID, TenderID: tenderID, SentAt: p.now().UTC().Truncate(time.Microsecond),
		SentByID: id.UserID, KTIVersionID: kti.ID, BundleObjectKey: commercial.BundleObjectKey(id.TenantID, handoffID),
		BundleVersionIDs: []uuid.UUID{boq.ID},
	}
	if estimate != nil {
		h.BundleVersionIDs = append(h.BundleVersionIDs, estimate.ID)
	}
	res, replayed, err := p.d.Writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease:   p.d.Lease,
		Pending: &write.Pending{Type: resultHandoff, ID: handoffID},
		Call: func(ctx context.Context, _ bool) error {
			prices, err := p.d.Store.SelectedVendorPrices(ctx, id.TenantID, tenderID)
			if err != nil {
				return err
			}
			if prices == nil {
				prices = []commercial.VendorPrice{}
			}
			h.VendorPrices = prices
			body, err := p.bundle(ctx, h, boq, estimate)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(body)
			h.BundleHash, h.BundleSizeBytes = hex.EncodeToString(sum[:]), int64(len(body))
			return p.store(ctx, h, body)
		},
		Effect: func(ctx context.Context) (idempotency.Result, error) {
			if err := p.lockOpen(ctx, id.TenantID, tenderID); err != nil {
				return idempotency.Result{}, err
			}
			if err := p.d.Cited.LockCitable(ctx, id.TenantID, h.BundleVersionIDs); err != nil {
				return idempotency.Result{}, err
			}
			if err := p.d.Store.InsertHandoff(ctx, h); err != nil {
				return idempotency.Result{}, err
			}
			facts := commercial.HandoffMovedFacts(h.ID, "", commercial.HandoffSent)
			if err := p.append(ctx, id, tenderID, facts); err != nil {
				return idempotency.Result{}, err
			}
			return idempotency.Result{Status: 201, Type: resultHandoff, ID: h.ID}, nil
		},
	})
	if err != nil {
		return commercial.Handoff{}, false, err
	}
	got, err := p.read(ctx, id.TenantID, tenderID, res.ID)
	return got, replayed, err
}

// Return writes the priced result once (§7.6.7 steps 8 to 11). The Tender may be closed: a closed Tender's hand-offs are
// not changed by the close, and the route names no TENDER_CLOSED refusal (§2.18.12 rule 6).
func (p *Pricing) Return(ctx context.Context, id identity.Identity, tenderID, handoffID uuid.UUID, version int64, r commercial.PricedResult) (commercial.Handoff, error) {
	if err := p.writable(ctx, id, tenderID); err != nil && !isTenderClosed(err) {
		return commercial.Handoff{}, err
	}
	err := p.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if _, err := p.d.Tenders.Lock(ctx, id.TenantID, tenderID); err != nil {
			return err
		}
		cur, err := p.lock(ctx, id.TenantID, tenderID, handoffID)
		if err != nil {
			return err
		}
		// A repeat after the commit carries the old version, so the state is read first (§7.6.7 step 8).
		switch {
		case cur.ReturnedAt != nil:
			return errcode.New(errcode.PricingHandoffAlreadyReturned, "")
		case cur.RecordVersion != version:
			return staleSecurity(cur.RecordVersion)
		}
		native, err := p.d.Store.IsNativeFileDeliverable(ctx, id.TenantID, tenderID, r.DeliverableID)
		if err != nil {
			return err
		}
		if !native {
			return errcode.New(errcode.PricedDeliverableInvalid, "").WithFields(errcode.FieldError{
				Field: "priced_deliverable_id", Message: "is not a native-file Deliverable of the Tender",
			})
		}
		err = p.d.Store.ReturnHandoff(ctx, id.TenantID, handoffID, version, p.now().UTC().Truncate(time.Microsecond), r)
		if errors.Is(err, commercial.ErrNotFound) {
			return staleSecurity(cur.RecordVersion)
		}
		if err != nil {
			return err
		}
		return p.append(ctx, id, tenderID, commercial.HandoffMovedFacts(handoffID, commercial.HandoffSent, commercial.HandoffReturned))
	})
	if err != nil {
		return commercial.Handoff{}, err
	}
	return p.read(ctx, id.TenantID, tenderID, handoffID)
}

// writable admits a Tender/BD user or a Tender Admin with edit standing (§7.6.7 step 1). A closed Tender is returned with
// TENDER_CLOSED.
func (p *Pricing) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID) error {
	t, err := p.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return err
	}
	if err := p.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return err
	}
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

func (p *Pricing) lockOpen(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	locked, err := p.d.Tenders.Lock(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	if locked.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

// filed reads a document version the request names and refuses one that is not a live, clean and encrypted version of
// the Tender. A quarantined version is refused too, because the package leaves the platform (LLD §2.7, §7.6.7 steps 2
// and 3).
func (p *Pricing) filed(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, field string) (documents.Version, error) {
	bad := errcode.New(errcode.DocumentReferenceInvalid, "").WithFields(errcode.FieldError{
		Field: field, Message: "is not a filed document version of the Tender",
	})
	v, err := p.d.Documents.Get(ctx, tenantID, versionID)
	switch {
	case errors.Is(err, documents.ErrNotFound):
		return v, bad
	case err != nil:
		return v, err
	case v.TenderID == nil || *v.TenderID != tenderID || v.DeletedAt != nil || v.PurgedAt != nil:
		return v, bad
	}
	if err := documents.Citable(v); err != nil {
		return v, err
	}
	switch {
	case v.IngestState == documents.IngestQuarantined:
		return v, bad
	case !v.Encrypted():
		return v, errcode.New(errcode.DocumentScanPending, "")
	}
	return v, nil
}

type bundleFile struct {
	DocumentVersionID uuid.UUID `json:"document_version_id"`
	File              string    `json:"file"`
	ContentHash       string    `json:"content_hash"`
}

type bundleManifest struct {
	HandoffID        uuid.UUID   `json:"handoff_id"`
	TenderID         uuid.UUID   `json:"tender_id"`
	KTIVersionID     uuid.UUID   `json:"kti_version_id"`
	SentAt           time.Time   `json:"sent_at"`
	BillOfQuantities bundleFile  `json:"bill_of_quantities"`
	ResourceEstimate *bundleFile `json:"resource_estimate,omitempty"`
}

// bundle assembles the package as one zip: the bill of quantities, the resource estimate when named, the selected vendor
// price of each Package and a manifest. The Domain Profile names no field of the Key Tender Information as a pricing
// term, so the package holds none (§7.6.7 step 3). Entries carry the send time, so the bytes depend on the request alone.
func (p *Pricing) bundle(ctx context.Context, h commercial.Handoff, boq documents.Version, estimate *documents.Version) ([]byte, error) {
	var buf bytes.Buffer
	z := &zipper{zw: zip.NewWriter(&buf), at: h.SentAt}
	manifest := bundleManifest{HandoffID: h.ID, TenderID: h.TenderID, KTIVersionID: h.KTIVersionID, SentAt: h.SentAt}
	manifest.BillOfQuantities = p.copyVersion(ctx, z, h.TenantID, "bill_of_quantities", boq)
	if estimate != nil {
		f := p.copyVersion(ctx, z, h.TenantID, "resource_estimate", *estimate)
		manifest.ResourceEstimate = &f
	}
	z.json("vendor_prices.json", h.VendorPrices)
	z.json("manifest.json", manifest)
	if err := z.zw.Close(); z.err == nil {
		z.err = err
	}
	return buf.Bytes(), z.err
}

func (p *Pricing) copyVersion(ctx context.Context, z *zipper, tenantID uuid.UUID, dir string, v documents.Version) bundleFile {
	name := dir + "/" + fileName(v)
	f := bundleFile{DocumentVersionID: v.ID, File: name, ContentHash: v.ContentHash}
	if z.err != nil {
		return f
	}
	body, err := p.d.Documents.Open(ctx, tenantID, v)
	if err != nil {
		z.err = err
		return f
	}
	defer func() { _ = body.Close() }()
	z.write(name, body)
	return f
}

// zipper writes entries that carry one modified time; it keeps the first error and skips every write after it.
type zipper struct {
	zw  *zip.Writer
	at  time.Time
	err error
}

func (z *zipper) write(name string, from io.Reader) {
	w, err := z.zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: z.at})
	if err == nil {
		_, err = io.Copy(w, from)
	}
	z.err = err
}

func (z *zipper) json(name string, v any) {
	if z.err != nil {
		return
	}
	b, err := json.Marshal(v)
	z.err = err
	if err == nil {
		z.write(name, bytes.NewReader(b))
	}
}

// fileName is the name a version's file has in the package: its own base name, or its id when the name holds none.
func fileName(v documents.Version) string {
	if v.Name != nil {
		if base := path.Base(strings.ReplaceAll(*v.Name, `\`, "/")); base != "." && base != "/" && base != ".." {
			return base
		}
	}
	return v.ID.String()
}

// store seals the package under a new data key of the erasure key, bound to the hand-off, and stores it as one object
// whose metadata carries the wrapped key (§7.6.7 step 4).
func (p *Pricing) store(ctx context.Context, h commercial.Handoff, body []byte) error {
	dataKey, err := p.d.RecordKeys.RecordsDataKey(ctx, h.TenantID, handoffTable, h.ID)
	if err != nil {
		return err
	}
	defer dataKey.Close()
	sealed, err := envelope.SealAll(dataKey, body)
	if err != nil {
		return errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	key := h.BundleObjectKey
	upload, err := p.d.Objects.StartUpload(ctx, key, map[string]string{
		metaWrappedKey: string(dataKey.Wrapped()), "data-key-version": strconv.Itoa(dataKey.Version()),
	})
	if err == nil {
		err = p.d.Objects.UploadPart(ctx, key, upload, 1, sealed)
	}
	if err == nil {
		_, err = p.d.Objects.CompleteUpload(ctx, key, upload)
	}
	if err != nil {
		return errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
	}
	return nil
}

func (p *Pricing) read(ctx context.Context, tenantID, tenderID, handoffID uuid.UUID) (commercial.Handoff, error) {
	got, err := p.d.Store.GetHandoff(ctx, tenantID, handoffID)
	return ofTender(got, err, tenderID)
}

func (p *Pricing) lock(ctx context.Context, tenantID, tenderID, handoffID uuid.UUID) (commercial.Handoff, error) {
	got, err := p.d.Store.LockHandoff(ctx, tenantID, handoffID)
	return ofTender(got, err, tenderID)
}

// ofTender answers a hand-off of the Tender; another Tender's is not found.
func ofTender(got commercial.Handoff, err error, tenderID uuid.UUID) (commercial.Handoff, error) {
	switch {
	case errors.Is(err, commercial.ErrNotFound):
		return commercial.Handoff{}, errcode.New(errcode.PricingHandoffNotFound, "")
	case err != nil:
		return commercial.Handoff{}, err
	case got.TenderID != tenderID:
		return commercial.Handoff{}, errcode.New(errcode.PricingHandoffNotFound, "")
	}
	return got, nil
}

func (p *Pricing) append(ctx context.Context, id identity.Identity, tenderID uuid.UUID, facts map[string]any) error {
	_, err := p.d.Evidence.Append(ctx, evidence.Draft{
		ID: p.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: p.now(), EntryType: commercial.EntryPricingHandoffMoved,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID,
	})
	return err
}
