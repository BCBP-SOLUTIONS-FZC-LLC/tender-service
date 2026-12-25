package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// exportLimiterName names the limiter of the download by link (§5.2.1.14.3).
const exportLimiterName = "export_download"

type TenantExportDeps struct {
	Tx      port.Transactor
	Store   portlc.DepartureStore
	Objects port.ObjectStore
	// RecordKeys unwraps the data keys of the export objects, which lie under the erasure key.
	RecordKeys port.RecordKeys
	Crypto     port.Encrypter
	Outbox     port.Outbox
	// Limiter counts the downloads by link per export id and per client address; nil admits every call.
	Limiter *ratelimit.Limiter
	// PerMinute is the calls per minute of one export id and of one client address.
	PerMinute int64
	// LinkBaseURL is the front-end page of the link; Window is how long after the window opened the link lasts.
	LinkBaseURL string
	Window      time.Duration
	// Random is the source of link tokens; nil is the operating system's.
	Random io.Reader
	// Writes keeps the Idempotency-Key of a link request, so a retried request returns the link it first minted; nil serves
	// every request as new.
	Writes *write.Runner
	// Now is the clock the link's expiry is read against; nil is the host's.
	Now func() time.Time
	// Metrics counts a tampered object read; nil counts nothing.
	Metrics port.Metrics
}

// TenantExports serves the export of a departing tenant (§5.2.1.12.4, §5.2.1.14).
type TenantExports struct{ d TenantExportDeps }

func NewTenantExports(d TenantExportDeps) *TenantExports {
	if d.Random == nil {
		d.Random = rand.Reader
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &TenantExports{d: d}
}

// ExportView is the TenantExport of §5.2.1.14.1.
type ExportView struct {
	ExportID       uuid.UUID
	State          string
	ManifestSHA256 string
	Parts          []lifecycle.ExportPart
}

// LinkView is the TenantExportLink of §5.2.1.12.4.
type LinkView struct {
	ExportID  uuid.UUID
	Link      string
	ExpiresAt time.Time
	Recipient string
}

// PartContent is one decrypted part, readable at any offset, so a Range request seeks.
type PartContent struct {
	Content io.ReaderAt
	Size    int64
	Name    string
	// TenantID and ExportID name what a download event records.
	TenantID uuid.UUID
	ExportID uuid.UUID
	key      *libenv.DataKey
}

// Close releases the data key; Content cannot be read afterwards.
func (c PartContent) Close() { c.key.Close() }

func exportNotFound() error { return errcode.New(errcode.TenantExportNotFound, "") }

// Parts lists the export while the window is open (§5.2.1.14.1).
func (e *TenantExports) Parts(ctx context.Context, id identity.Identity) (ExportView, error) {
	if !id.IsTenantAdmin() {
		return ExportView{}, errcode.New(errcode.RoleInsufficient, "")
	}
	d, err := e.departure(ctx, id.TenantID)
	if err != nil {
		return ExportView{}, err
	}
	if !d.OfferedInInterface() || d.ExportID == nil || e.expired(d) {
		return ExportView{}, exportNotFound()
	}
	parts := d.ExportParts
	if parts == nil {
		parts = []lifecycle.ExportPart{}
	}
	return ExportView{ExportID: *d.ExportID, State: d.State, ManifestSHA256: d.ExportManifestHash, Parts: parts}, nil
}

// Part opens a part of the tenant's own ready export (§5.2.1.14.2).
func (e *TenantExports) Part(ctx context.Context, id identity.Identity, name string) (PartContent, error) {
	if !id.IsTenantAdmin() {
		return PartContent{}, errcode.New(errcode.RoleInsufficient, "")
	}
	d, err := e.departure(ctx, id.TenantID)
	if err != nil {
		return PartContent{}, err
	}
	return e.open(ctx, d, name)
}

// ByLink opens a part for the holder of the emailed link (§5.2.1.14.3). Every call counts toward the limit before the
// token is looked at, so a wrong token counts too.
func (e *TenantExports) ByLink(ctx context.Context, exportID uuid.UUID, name, token, client string) (PartContent, error) {
	if e.d.Limiter != nil {
		address := uuid.NewSHA1(uuid.NameSpaceURL, []byte(client))
		// The address is counted under no export, so a caller that names another export id gets no new allowance.
		if err := e.d.Limiter.Allow(ctx, uuid.Nil, address, exportLimiterName, ratelimit.Limit{PerUser: e.d.PerMinute}); err != nil {
			return PartContent{}, err
		}
		if err := e.d.Limiter.Allow(ctx, exportID, address, exportLimiterName, ratelimit.Limit{PerTenant: e.d.PerMinute}); err != nil {
			return PartContent{}, err
		}
	}
	if !lifecycle.ValidToken(token) {
		return PartContent{}, errcode.New(errcode.ValidationFailed, "token must be 256 bits of base64url")
	}
	d, err := e.d.Store.DepartureByExport(ctx, exportID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return PartContent{}, exportNotFound()
	}
	if err != nil {
		return PartContent{}, err
	}
	if !d.TokenMatches(token) {
		return PartContent{}, exportNotFound()
	}
	return e.open(ctx, d, name)
}

// Downloaded records a download call with the first and last byte it serves (§19.6 export step 9).
func (e *TenantExports) Downloaded(ctx context.Context, c PartContent, channel string, rangeStart, rangeEnd int64) error {
	return e.d.Tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
		return e.d.Outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventTenantExportDownloaded, TenantID: c.TenantID, OrderingKey: c.TenantID, Subject: c.ExportID.String(),
			Payload: lifecycle.ExportDownloadedEvent(c.ExportID, c.Name, channel, rangeStart, rangeEnd),
		})
	})
}

// ResultTenantExportLink is the result type a keyed link request completes its idempotency row with.
const ResultTenantExportLink = "tenant_export_link"

// Link mints a new token for a ready export, which ends the earlier link (§5.2.1.12.4). A request with an Idempotency-Key
// that was answered returns the link it first minted, so a retry does not end the link that was emailed. The token is kept
// under the tenant's key beside the record for that replay, and goes with the record's export.
func (e *TenantExports) Link(ctx context.Context, tenantID, exportID uuid.UUID, key *write.Key) (LinkView, error) {
	keyed := key != nil && e.d.Writes != nil
	if keyed {
		if _, replayed, err := e.d.Writes.Replay(ctx, tenantID, key); err != nil || replayed {
			if err != nil {
				return LinkView{}, err
			}
			return e.replayLink(ctx, tenantID, exportID)
		}
	}
	d, err := e.departure(ctx, tenantID)
	if err != nil {
		return LinkView{}, err
	}
	if !e.linkable(d, exportID) {
		return LinkView{}, exportNotFound()
	}
	plain, err := e.d.Crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: lifecycle.DepartureTable, RowID: tenantID, Ciphertext: d.Protected}})
	if err != nil || len(plain) != 1 {
		return LinkView{}, errcode.New(errcode.EncryptionUnavailable, "")
	}
	raw := make([]byte, 32)
	if _, err := io.ReadFull(e.d.Random, raw); err != nil {
		return LinkView{}, err
	}
	token, sum, err := lifecycle.NewLinkToken(raw)
	if err != nil {
		return LinkView{}, err
	}
	if !keyed {
		set, err := e.d.Store.SetExportToken(ctx, tenantID, exportID, sum, "")
		if err != nil {
			return LinkView{}, err
		}
		if !set {
			return LinkView{}, exportNotFound()
		}
		return e.linkView(d, exportID, token, string(plain[0])), nil
	}
	protected, err := e.d.Crypto.Encrypt(ctx, tenantID, lifecycle.DepartureTable, exportID, []byte(token))
	if err != nil {
		return LinkView{}, errcode.New(errcode.EncryptionUnavailable, "")
	}
	_, replayed, err := e.d.Writes.Local(ctx, tenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		set, err := e.d.Store.SetExportToken(ctx, tenantID, exportID, sum, protected)
		if err != nil {
			return idempotency.Result{}, err
		}
		if !set {
			return idempotency.Result{}, exportNotFound()
		}
		return idempotency.Result{Status: 200, Type: ResultTenantExportLink, ID: exportID}, nil
	})
	if err != nil {
		return LinkView{}, err
	}
	if replayed {
		return e.replayLink(ctx, tenantID, exportID)
	}
	return e.linkView(d, exportID, token, string(plain[0])), nil
}

// linkable is true for a ready export of the record that has not expired.
func (e *TenantExports) linkable(d lifecycle.Departure, exportID uuid.UUID) bool {
	return d.State == lifecycle.DepartureExportReady && d.ExportID != nil && *d.ExportID == exportID && d.Protected != "" && !e.expired(d)
}

// replayLink answers a keyed request that was answered before with the link the record still holds.
func (e *TenantExports) replayLink(ctx context.Context, tenantID, exportID uuid.UUID) (LinkView, error) {
	d, err := e.departure(ctx, tenantID)
	if err != nil {
		return LinkView{}, err
	}
	if !e.linkable(d, exportID) || d.ExportLinkProtected == "" {
		return LinkView{}, exportNotFound()
	}
	plain, err := e.d.Crypto.Decrypt(ctx, tenantID, []port.Protected{
		{Table: lifecycle.DepartureTable, RowID: tenantID, Ciphertext: d.Protected},
		{Table: lifecycle.DepartureTable, RowID: exportID, Ciphertext: d.ExportLinkProtected},
	})
	if err != nil || len(plain) != 2 {
		return LinkView{}, errcode.New(errcode.EncryptionUnavailable, "")
	}
	return e.linkView(d, exportID, string(plain[1]), string(plain[0])), nil
}

func (e *TenantExports) linkView(d lifecycle.Departure, exportID uuid.UUID, token, recipient string) LinkView {
	expires, _ := d.LinkExpiresAt(e.d.Window)
	return LinkView{
		ExportID: exportID, Link: strings.TrimRight(e.d.LinkBaseURL, "/") + "/" + exportID.String() + "#" + token,
		ExpiresAt: expires, Recipient: recipient,
	}
}

// expired reports whether the export's window, and so its link, has ended at the clock's time (§5.2.1.14, §19.6 export step 8).
func (e *TenantExports) expired(d lifecycle.Departure) bool {
	end, ok := d.LinkExpiresAt(e.d.Window)
	return ok && !e.d.Now().Before(end)
}

func (e *TenantExports) departure(ctx context.Context, tenantID uuid.UUID) (lifecycle.Departure, error) {
	d, err := e.d.Store.Departure(ctx, tenantID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return lifecycle.Departure{}, exportNotFound()
	}
	return d, err
}

// open reads the part's header, unwraps its data key and returns the decrypting reader. The part name is checked against the
// export's own part list before it names an object key.
func (e *TenantExports) open(ctx context.Context, d lifecycle.Departure, name string) (PartContent, error) {
	if d.State != lifecycle.DepartureExportReady || d.ExportID == nil || !lifecycle.IsExportFile(name) || e.expired(d) {
		return PartContent{}, exportNotFound()
	}
	part, ok := d.Part(name)
	if !ok {
		return PartContent{}, exportNotFound()
	}
	key := lifecycle.ExportObjectKey(d.TenantID, name)
	head, err := e.d.Objects.GetRange(ctx, key, "", 0, 4)
	if err != nil {
		return PartContent{}, objectError(err)
	}
	if len(head) != 4 {
		return PartContent{}, errors.New("tenant export: the object has no header")
	}
	n := int64(binary.BigEndian.Uint32(head))
	wrapped, err := e.d.Objects.GetRange(ctx, key, "", 4, n)
	if err != nil {
		return PartContent{}, objectError(err)
	}
	plainKey, err := e.d.RecordKeys.UnwrapRecordsDataKey(ctx, d.TenantID, lifecycle.DepartureTable, *d.ExportID, string(wrapped))
	if err != nil {
		return PartContent{}, errcode.New(errcode.EncryptionUnavailable, "")
	}
	base := 4 + n
	at := port.TamperCountingAt(e.d.Metrics, envelope.NewReaderAt(plainKey, part.SizeBytes, func(offset, length int64) ([]byte, error) {
		b, err := e.d.Objects.GetRange(ctx, key, "", base+offset, length)
		if err != nil {
			return nil, objectError(err)
		}
		return b, nil
	}))
	return PartContent{Content: at, Size: part.SizeBytes, Name: name, TenantID: d.TenantID, ExportID: *d.ExportID, key: plainKey}, nil
}

func objectError(err error) error {
	if errors.Is(err, port.ErrObjectMissing) {
		return exportNotFound()
	}
	return errcode.New(errcode.ObjectStoreUnavailable, "")
}
