package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
)

// exportLimiterName names the limiter of the download by link (§5.2.1.14.3).
const exportLimiterName = "export_download"

type TenantExportDeps struct {
	Tx      port.Transactor
	Store   portlc.DepartureStore
	Objects port.ObjectStore
	Keys    port.KeyService
	Crypto  port.Encrypter
	Outbox  port.Outbox
	// Limiter counts the downloads by link per export id and per client address; nil admits every call.
	Limiter *ratelimit.Limiter
	// PerMinute is the calls per minute of one export id and of one client address.
	PerMinute int64
	// LinkBaseURL is the front-end page of the link; Window is how long after the window opened the link lasts.
	LinkBaseURL string
	Window      time.Duration
	// Random is the source of link tokens; nil is the operating system's.
	Random io.Reader
}

// TenantExports serves the export of a departing tenant (§5.2.1.12.4, §5.2.1.14).
type TenantExports struct{ d TenantExportDeps }

func NewTenantExports(d TenantExportDeps) *TenantExports {
	if d.Random == nil {
		d.Random = rand.Reader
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
}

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
	if !d.OfferedInInterface() || d.ExportID == nil {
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
		lim := ratelimit.Limit{PerUser: e.d.PerMinute, PerTenant: e.d.PerMinute}
		if err := e.d.Limiter.Allow(ctx, exportID, uuid.NewSHA1(uuid.NameSpaceURL, []byte(client)), exportLimiterName, lim); err != nil {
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

// Downloaded records a download that started at byte zero (§19.6 export step 9).
func (e *TenantExports) Downloaded(ctx context.Context, c PartContent, channel string) error {
	return e.d.Tx.RunInTenantTx(ctx, c.TenantID, func(ctx context.Context) error {
		return e.d.Outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventTenantExportDownloaded, TenantID: c.TenantID, OrderingKey: c.TenantID, Subject: c.ExportID.String(),
			Payload: lifecycle.ExportDownloadedEvent(c.ExportID, c.Name, channel),
		})
	})
}

// Link mints a new token for a ready export, which ends the earlier link (§5.2.1.12.4).
func (e *TenantExports) Link(ctx context.Context, tenantID, exportID uuid.UUID) (LinkView, error) {
	d, err := e.departure(ctx, tenantID)
	if err != nil {
		return LinkView{}, err
	}
	if d.State != lifecycle.DepartureExportReady || d.ExportID == nil || *d.ExportID != exportID || d.Protected == "" {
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
	set, err := e.d.Store.SetExportToken(ctx, tenantID, exportID, sum)
	if err != nil {
		return LinkView{}, err
	}
	if !set {
		return LinkView{}, exportNotFound()
	}
	opened := d.WindowOpenedAt
	if opened == nil {
		opened = d.ExportReadyAt
	}
	var expires time.Time
	if opened != nil {
		expires = opened.Add(e.d.Window)
	}
	return LinkView{
		ExportID: exportID, Link: strings.TrimRight(e.d.LinkBaseURL, "/") + "/" + exportID.String() + "#" + token,
		ExpiresAt: expires, Recipient: string(plain[0]),
	}, nil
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
	if d.State != lifecycle.DepartureExportReady || d.ExportID == nil || !lifecycle.IsExportFile(name) {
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
	plainKey, err := e.d.Keys.UnwrapDataKey(ctx, d.TenantID, lifecycle.DepartureTable, *d.ExportID, string(wrapped))
	if err != nil {
		return PartContent{}, errcode.New(errcode.EncryptionUnavailable, "")
	}
	base := 4 + n
	at := envelope.NewReaderAt(plainKey, part.SizeBytes, func(offset, length int64) ([]byte, error) {
		b, err := e.d.Objects.GetRange(ctx, key, "", base+offset, length)
		if err != nil {
			return nil, objectError(err)
		}
		return b, nil
	})
	return PartContent{Content: at, Size: part.SizeBytes, Name: name, TenantID: d.TenantID, ExportID: *d.ExportID}, nil
}

func objectError(err error) error {
	if errors.Is(err, port.ErrObjectMissing) {
		return exportNotFound()
	}
	return errcode.New(errcode.ObjectStoreUnavailable, "")
}
