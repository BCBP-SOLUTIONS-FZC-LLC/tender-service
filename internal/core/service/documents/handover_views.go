package documents

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

type (
	HandoverCursor = portlc.HandoverCursor
	Handover       = lifecycle.Handover
	HandoverState  = lifecycle.HandoverState
	FileLink       = lifecycle.FileLink
	LinkState      = lifecycle.LinkState
)

// LinkNeedsDownload and LinkNotNeeded are the link states the HTTP layer names.
const (
	LinkNeedsDownload = lifecycle.LinkNeedsDownload
	LinkNotNeeded     = lifecycle.LinkNotNeeded
)

const (
	HandoverListHeld    = "held"
	HandoverListExpired = "expired"
)

// HandoverView is a handover with its decrypted content, which is nil once the purge cleared it.
type HandoverView struct {
	lifecycle.Handover
	Content         *lifecycle.HandoverContent
	Links           []lifecycle.FileLink
	AttachmentCount int
	// Matched is the matched Tender, set only for a caller with standing on it.
	Matched *lifecycle.Tender
}

// HandoverDetail adds the handover's files.
type HandoverDetail struct {
	HandoverView
	Attachments []documents.Version
}

type HandoverPage struct {
	Items []HandoverView
	Next  *HandoverCursor
}

// List is the mail held for a person, or the mail closed by expiry that can be reopened (LLD §7.1.16).
func (h *Handovers) List(ctx context.Context, id identity.Identity, status string, after *HandoverCursor, limit int) (HandoverPage, error) {
	if err := h.docs.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return HandoverPage{}, err
	}
	read := h.store.Held
	if status == HandoverListExpired {
		read = h.store.Reopenable
	}
	rows, err := read(ctx, id.TenantID, after, limit+1)
	if err != nil {
		return HandoverPage{}, err
	}
	var page HandoverPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		at := last.ReceivedAt
		if status == HandoverListExpired && last.DecidedAt != nil {
			at = *last.DecidedAt
		}
		page.Next = &HandoverCursor{At: at, ID: last.ID}
	}
	page.Items, _, err = h.views(ctx, id, rows)
	return page, err
}

// Detail is one handover with its text and files. A filed one needs standing on its Tender (LLD §7.1.16 step 6).
func (h *Handovers) Detail(ctx context.Context, id identity.Identity, handoverID uuid.UUID) (HandoverDetail, error) {
	if err := h.docs.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return HandoverDetail{}, err
	}
	stored, err := h.read(ctx, id.TenantID, handoverID)
	if err != nil {
		return HandoverDetail{}, err
	}
	if stored.State.Filed() && stored.TenderID != nil {
		_, err := h.docs.tenders.Load(ctx, id, *stored.TenderID, access.LevelView, false)
		if withoutStanding(err) {
			return HandoverDetail{}, errcode.New(errcode.HandoverNotFound, "")
		}
		if err != nil {
			return HandoverDetail{}, err
		}
	}
	views, files, err := h.views(ctx, id, []lifecycle.Handover{stored})
	if err != nil {
		return HandoverDetail{}, err
	}
	return HandoverDetail{HandoverView: views[0], Attachments: files[0]}, nil
}

func (h *Handovers) read(ctx context.Context, tenantID, handoverID uuid.UUID) (lifecycle.Handover, error) {
	stored, err := h.store.GetHandover(ctx, tenantID, handoverID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return stored, errcode.New(errcode.HandoverNotFound, "")
	}
	return stored, err
}

func withoutStanding(err error) bool {
	e, ok := errcode.As(err)
	return ok && (e.Code == errcode.TenderNotFound || e.Code == errcode.GrantLevelInsufficient)
}

// contents decrypts a page in one call. A handover whose text was cleared answers nil.
func (h *Handovers) contents(ctx context.Context, tenantID uuid.UUID, rows []lifecycle.Handover) ([]*lifecycle.HandoverContent, error) {
	var items []port.Protected
	var at []int
	for i, r := range rows {
		if r.Protected != nil {
			items = append(items, port.Protected{Table: handoverTable, RowID: r.ID, Ciphertext: *r.Protected})
			at = append(at, i)
		}
	}
	out := make([]*lifecycle.HandoverContent, len(rows))
	if len(items) == 0 {
		return out, nil
	}
	plain, err := h.crypto.Decrypt(ctx, tenantID, items)
	if err != nil {
		return nil, err
	}
	for i, p := range plain {
		c, err := lifecycle.DecodeHandoverContent(p)
		if err != nil {
			return nil, err
		}
		out[at[i]] = &c
	}
	return out, nil
}

func (h *Handovers) views(ctx context.Context, id identity.Identity, rows []lifecycle.Handover) ([]HandoverView, [][]documents.Version, error) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	contents, err := h.contents(ctx, id.TenantID, rows)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	links, err := h.store.Links(ctx, id.TenantID, ids)
	if err != nil {
		return nil, nil, err
	}
	views, files := make([]HandoverView, len(rows)), make([][]documents.Version, len(rows))
	for i, r := range rows {
		if files[i], err = h.versions.HandoverVersions(ctx, id.TenantID, r.ID); err != nil {
			return nil, nil, err
		}
		views[i] = HandoverView{Handover: r, Content: contents[i], Links: links[r.ID], AttachmentCount: len(files[i])}
		if r.MatchedTenderID == nil {
			continue
		}
		// A matched Tender the caller has no standing on, or whose grant cannot be read, is not shown.
		t, err := h.docs.tenders.Load(ctx, id, *r.MatchedTenderID, access.LevelView, false)
		if _, refused := errcode.As(err); refused {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		views[i].Matched = &t
	}
	return views, files, nil
}
