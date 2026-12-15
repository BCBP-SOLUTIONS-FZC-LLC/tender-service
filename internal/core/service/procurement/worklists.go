package procurement

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

type WorkListDeps struct {
	Store    portproc.WorkListStore
	Tenders  portlc.TenderAccess
	SysDepts port.SystemDepartments
	Profiles port.ProfileSource
	Grants   port.Grants
	// FlagHours is VENDOR_ISSUE_FLAG_HOURS and Horizon is WORK_LIST_HORIZON (§7.5.6 steps 4 and 5).
	FlagHours int64
	Horizon   time.Duration
}

// WorkLists reads the proposed vendor issues and the Procurement work list (§7.5.6).
type WorkLists struct {
	d   WorkListDeps
	now func() time.Time
}

func NewWorkLists(d WorkListDeps) *WorkLists { return &WorkLists{d: d, now: time.Now} }

// grantBatch is the most pairs one batch grant check of the Tender ACL Service takes (§16.3).
const grantBatch = 50

// maxScan bounds one read of the work list's restricted-row scan.
const maxScan = 400

// ProposedIssues lists the proposed vendor issues of one Tender (§7.5.6 steps 1 to 4 and 7).
func (s *WorkLists) ProposedIssues(ctx context.Context, id identity.Identity, tenderID uuid.UUID, after *procurement.Cursor, limit int) (
	[]procurement.WorkItem, *procurement.Cursor, error,
) {
	if err := s.procurementUser(ctx, id); err != nil {
		return nil, nil, err
	}
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, nil, err
	}
	roles, err := s.issueRoles(ctx, id.TenantID)
	if err != nil {
		return nil, nil, err
	}
	items, more, err := s.read(ctx, id, limit, after, false, func(n int, after *procurement.Cursor) ([]procurement.WorkItem, error) {
		return s.d.Store.ProposedIssues(ctx, id.TenantID, &tenderID, roles, after, n)
	})
	if err != nil {
		return nil, nil, err
	}
	return s.flag(items), nextAfter(items, more), nil
}

// WorkList lists what Procurement acts on across Tenders: the proposed vendor issues first, then the Packages that
// close inside the horizon (§7.5.6 steps 5 to 7). A cursor of a kind the query leaves out is INVALID_CURSOR.
func (s *WorkLists) WorkList(ctx context.Context, id identity.Identity, q procurement.WorkQuery) ([]procurement.WorkItem, *procurement.Cursor, error) {
	if err := s.procurementUser(ctx, id); err != nil {
		return nil, nil, err
	}
	if c := q.After; c != nil && (c.Kind == procurement.KindProposedIssue && !q.Issues || c.Kind == procurement.KindClosingPackage && !q.Closing) {
		return nil, nil, errcode.New(errcode.InvalidCursor, "")
	}
	after := q.After
	var out []procurement.WorkItem
	if q.Issues && (after == nil || after.Kind == procurement.KindProposedIssue) {
		roles, err := s.issueRoles(ctx, id.TenantID)
		if err != nil {
			return nil, nil, err
		}
		items, more, err := s.read(ctx, id, q.Limit, after, true, func(n int, after *procurement.Cursor) ([]procurement.WorkItem, error) {
			return s.d.Store.ProposedIssues(ctx, id.TenantID, nil, roles, after, n)
		})
		if err != nil {
			return nil, nil, err
		}
		out, after = items, nil
		if more || len(out) == q.Limit && q.Closing {
			return s.flag(out), nextAfter(out, true), nil
		}
	}
	if q.Closing {
		horizon := q.Horizon
		if horizon == 0 {
			horizon = s.d.Horizon
		}
		until := s.now().Add(horizon)
		items, more, err := s.read(ctx, id, q.Limit-len(out), after, true, func(n int, after *procurement.Cursor) ([]procurement.WorkItem, error) {
			return s.d.Store.ClosingPackages(ctx, id.TenantID, until, after, n)
		})
		if err != nil {
			return nil, nil, err
		}
		out = append(out, items...)
		return s.flag(out), nextAfter(out, more), nil
	}
	return s.flag(out), nil, nil
}

// procurementUser admits a member of the Procurement department at any level (§7.5.6 step 7).
func (s *WorkLists) procurementUser(ctx context.Context, id identity.Identity) error {
	sys, err := s.d.SysDepts.Resolve(ctx, id.TenantID)
	if err != nil {
		return err
	}
	if !sys.IsProcurement(id) {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// issueRoles reads the document roles of client addenda and clarifications from the latest profile (§7.5.6 step 1).
func (s *WorkLists) issueRoles(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	prof, err := s.d.Profiles.Latest(ctx, tenantID)
	if err != nil {
		return nil, errcode.Wrap(errcode.ProfileUnresolvable, "", err)
	}
	return prof.VendorIssueRoles(), nil
}

// read reads rows until the page holds limit kept rows or the rows end, and reports whether a kept row follows the
// page. With restricted set, a row of a restricted Tender is kept only when the batch grant check gives the caller view
// level; a failed check fails the read (§7.5.6 step 6).
func (s *WorkLists) read(ctx context.Context, id identity.Identity, limit int, after *procurement.Cursor, restricted bool,
	fetch func(n int, after *procurement.Cursor) ([]procurement.WorkItem, error),
) ([]procurement.WorkItem, bool, error) {
	var shown []procurement.WorkItem
	// A pass that reads to its end doubles the next read, so a run of hidden rows costs few reads and grant checks.
	for n := limit + 1; ; n = min(2*n, maxScan) {
		rows, err := fetch(n, after)
		if err != nil {
			return nil, false, err
		}
		allowed := map[uuid.UUID]bool{}
		if restricted {
			if allowed, err = s.viewable(ctx, id, rows); err != nil {
				return nil, false, err
			}
		}
		for _, r := range rows {
			if r.Restricted && restricted && !allowed[r.TenderID] {
				continue
			}
			if len(shown) == limit {
				return shown, true, nil
			}
			shown = append(shown, r)
		}
		if len(rows) < n {
			return shown, false, nil
		}
		last := rows[len(rows)-1].CursorOf()
		after = &last
	}
}

// viewable names the restricted Tenders of the rows on which the caller holds a live grant at view level.
func (s *WorkLists) viewable(ctx context.Context, id identity.Identity, rows []procurement.WorkItem) (map[uuid.UUID]bool, error) {
	var pairs []port.GrantPair
	seen := map[uuid.UUID]bool{}
	for _, r := range rows {
		if r.Restricted && !seen[r.TenderID] {
			seen[r.TenderID] = true
			pairs = append(pairs, port.GrantPair{TenderID: r.TenderID, UserID: id.UserID})
		}
	}
	allowed := map[uuid.UUID]bool{}
	now := s.now()
	for batch := range slices.Chunk(pairs, grantBatch) {
		grants, err := s.d.Grants.BatchCheck(ctx, id.TenantID, batch)
		if err != nil {
			return nil, err
		}
		for i, g := range grants {
			allowed[batch[i].TenderID] = g.Allows(access.LevelView, now)
		}
	}
	return allowed, nil
}

// flag marks the items whose offer due date is inside the flag window (§7.5.6 step 4).
func (s *WorkLists) flag(items []procurement.WorkItem) []procurement.WorkItem {
	limit := s.now().Add(time.Duration(s.d.FlagHours) * time.Hour)
	for i := range items {
		items[i].Flagged = items[i].OfferDueAt != nil && !items[i].OfferDueAt.After(limit)
	}
	return items
}

// nextAfter is the cursor after the last item of a page that more rows follow.
func nextAfter(items []procurement.WorkItem, more bool) *procurement.Cursor {
	if !more || len(items) == 0 {
		return nil
	}
	c := items[len(items)-1].CursorOf()
	return &c
}
