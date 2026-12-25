package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var (
	_ portlc.HandoverStore      = (*Store)(nil)
	_ portlc.HandoverTextPurger = (*Store)(nil)
	_ portlc.HandoverClaimer    = (*Store)(nil)
)

// defaultHoldDays is handover_hold_days of a tenant without a settings row (LLD §3.8).
const defaultHoldDays = 14

func handover(r sqlcgen.Handover) lifecycle.Handover {
	h := lifecycle.Handover{
		ID: r.ID, TenantID: r.TenantID, MessageRef: r.MessageRef, State: lifecycle.HandoverState(r.State),
		ReceivedAt: r.ReceivedAt, HoldExpiresAt: r.HoldExpiresAt, DecidedAt: pg.FromTimestamp(r.DecidedAt),
		DecidedBy: pg.FromUUID(r.DecidedBySubjectID), PurgedAt: pg.FromTimestamp(r.PurgedAt),
		InternetMessageID: pg.FromText(r.InternetMessageID), ThreadRefs: r.ThreadRefs, SenderCheck: string(r.SenderCheck),
		MailKind: string(r.MailKind), MailKindSource: string(r.MailKindSource), Unreadable: r.Unreadable,
		MatchedTenderID: pg.FromUUID(r.MatchedTenderID), TenderID: pg.FromUUID(r.TenderID), Protected: pg.FromText(r.Protected),
		RecordVersion: r.RecordVersion,
	}
	if r.RejectionReason.Valid {
		reason := string(r.RejectionReason.HandoverRejectionReason)
		h.RejectionReason = &reason
	}
	if s := pg.FromNumeric(r.MailKindConfidence); s != nil {
		if f, err := strconv.ParseFloat(*s, 64); err == nil {
			h.MailKindConfidence = &f
		}
	}
	h.HoldReasons = holdReasons(r.HoldReasons)
	return h
}

// holdReasons reads the text of the array, such as {unreadable,matches_tender}; no label needs quoting.
func holdReasons(array *string) []lifecycle.HoldReason {
	if array == nil {
		return nil
	}
	var out []lifecycle.HoldReason
	for label := range strings.SplitSeq(strings.Trim(*array, "{}"), ",") {
		if label != "" {
			out = append(out, lifecycle.HoldReason(label))
		}
	}
	return out
}

func fileLink(r sqlcgen.HandoverFileLink) lifecycle.FileLink {
	l := lifecycle.FileLink{HandoverID: r.HandoverID, LinkNo: int(r.LinkNo), State: lifecycle.LinkState(r.State)}
	if r.Reason.Valid {
		reason := string(r.Reason.HandoverLinkReason)
		l.Reason = &reason
	}
	return l
}

func (s *Store) one(ctx context.Context, read func(*sqlcgen.Queries) (sqlcgen.Handover, error)) (lifecycle.Handover, error) {
	var row sqlcgen.Handover
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = read(q)
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.Handover{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.Handover{}, err
	}
	return handover(row), nil
}

func (s *Store) many(ctx context.Context, read func(*sqlcgen.Queries) ([]sqlcgen.Handover, error)) ([]lifecycle.Handover, error) {
	var rows []sqlcgen.Handover
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = read(q)
		return e
	})
	out := make([]lifecycle.Handover, len(rows))
	for i, r := range rows {
		out[i] = handover(r)
	}
	return out, err
}

func (s *Store) ByMessageRef(ctx context.Context, tenantID uuid.UUID, messageRef string) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.GetHandoverByMessageRef(ctx, sqlcgen.GetHandoverByMessageRefParams{TenantID: tenantID, MessageRef: messageRef})
	})
}

func (s *Store) GetHandover(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.GetHandover(ctx, sqlcgen.GetHandoverParams{TenantID: tenantID, ID: id})
	})
}

func (s *Store) LockHandover(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.GetHandoverForUpdate(ctx, sqlcgen.GetHandoverForUpdateParams{TenantID: tenantID, ID: id})
	})
}

func (s *Store) InsertHandover(ctx context.Context, h lifecycle.Handover, holdDays int) (lifecycle.Handover, bool, error) {
	var conf *string
	if h.MailKindConfidence != nil {
		c := strconv.FormatFloat(*h.MailKindConfidence, 'f', 3, 64)
		conf = &c
	}
	numeric, err := pg.Numeric(conf)
	if err != nil {
		return h, false, fmt.Errorf("mail kind confidence: %w", err)
	}
	refs := h.ThreadRefs
	if refs == nil {
		refs = []string{}
	}
	// Sent as text: the pool registers no codec for the enum's array.
	var reasons []string
	for _, r := range h.HoldReasons {
		reasons = append(reasons, string(r))
	}
	out, err := s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.InsertHandover(ctx, sqlcgen.InsertHandoverParams{
			ID: h.ID, TenantID: h.TenantID, MessageRef: h.MessageRef, State: sqlcgen.HandoverState(h.State), ReceivedAt: h.ReceivedAt,
			HoldDays: int32(holdDays), InternetMessageID: pg.Text(h.InternetMessageID), ThreadRefs: refs, //nolint:gosec // 1 to 365
			SenderCheck: sqlcgen.HandoverSenderCheck(h.SenderCheck), MailKind: sqlcgen.HandoverMailKind(h.MailKind),
			MailKindSource: sqlcgen.HandoverMailKindSource(h.MailKindSource), MailKindConfidence: numeric, Unreadable: h.Unreadable,
			HoldReasons: reasons, MatchedTenderID: pg.UUID(h.MatchedTenderID), TenderID: pg.UUID(h.TenderID),
			Protected: pg.Text(h.Protected),
		})
	})
	if errors.Is(err, lifecycle.ErrNotFound) {
		return h, false, nil
	}
	return out, err == nil, err
}

func (s *Store) HoldDays(ctx context.Context, tenantID uuid.UUID) (int, error) {
	var days int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		days, e = q.GetHandoverHoldDays(ctx, tenantID)
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return defaultHoldDays, nil
	}
	return int(days), err
}

func (s *Store) InsertLink(ctx context.Context, tenantID uuid.UUID, l lifecycle.FileLink) error {
	var reason sqlcgen.NullHandoverLinkReason
	if l.Reason != nil {
		reason = sqlcgen.NullHandoverLinkReason{HandoverLinkReason: sqlcgen.HandoverLinkReason(*l.Reason), Valid: true}
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.InsertHandoverFileLink(ctx, sqlcgen.InsertHandoverFileLinkParams{
			TenantID: tenantID, HandoverID: l.HandoverID, LinkNo: int16(l.LinkNo), //nolint:gosec // 1 to 100
			State: sqlcgen.HandoverLinkState(l.State), Reason: reason,
		})
	})
}

func (s *Store) Links(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID][]lifecycle.FileLink, error) {
	var rows []sqlcgen.HandoverFileLink
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListHandoverLinks(ctx, sqlcgen.ListHandoverLinksParams{TenantID: tenantID, HandoverIds: pg.UUIDs(ids)})
		return e
	})
	out := map[uuid.UUID][]lifecycle.FileLink{}
	for _, r := range rows {
		out[r.HandoverID] = append(out[r.HandoverID], fileLink(r))
	}
	return out, err
}

func (s *Store) link(ctx context.Context, read func(*sqlcgen.Queries) (sqlcgen.HandoverFileLink, error)) (lifecycle.FileLink, error) {
	var row sqlcgen.HandoverFileLink
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = read(q)
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.FileLink{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.FileLink{}, err
	}
	return fileLink(row), nil
}

func (s *Store) LinkForUpdate(ctx context.Context, tenantID, handoverID uuid.UUID, linkNo int) (lifecycle.FileLink, error) {
	return s.link(ctx, func(q *sqlcgen.Queries) (sqlcgen.HandoverFileLink, error) {
		return q.GetHandoverLinkForUpdate(ctx, sqlcgen.GetHandoverLinkForUpdateParams{
			TenantID: tenantID, HandoverID: handoverID, LinkNo: int16(linkNo), //nolint:gosec // bounded by the route
		})
	})
}

func (s *Store) MoveLink(ctx context.Context, tenantID, handoverID uuid.UUID, linkNo int, to lifecycle.LinkState, by uuid.UUID) (lifecycle.FileLink, error) {
	return s.link(ctx, func(q *sqlcgen.Queries) (sqlcgen.HandoverFileLink, error) {
		return q.MoveHandoverLink(ctx, sqlcgen.MoveHandoverLinkParams{
			State: sqlcgen.HandoverLinkState(to), SubjectID: pg.UUID(&by), TenantID: tenantID, HandoverID: handoverID,
			LinkNo: int16(linkNo), //nolint:gosec // bounded by the route
		})
	})
}

func (s *Store) ThreadMatches(ctx context.Context, tenantID uuid.UUID, refs []string) ([]lifecycle.MatchCandidate, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	var rows []sqlcgen.FindTendersByMailThreadRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.FindTendersByMailThread(ctx, sqlcgen.FindTendersByMailThreadParams{TenantID: tenantID, ThreadRefs: refs})
		return e
	})
	out := make([]lifecycle.MatchCandidate, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.MatchCandidate{TenderID: r.ID, ReceivedAt: r.ReceivedAt}
	}
	return out, err
}

func (s *Store) ReferenceCandidates(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.ReferenceCandidate, error) {
	var rows []sqlcgen.ListLiveClientReferencesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListLiveClientReferences(ctx, tenantID)
		return e
	})
	out := make([]lifecycle.ReferenceCandidate, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.ReferenceCandidate{
			MatchCandidate: lifecycle.MatchCandidate{TenderID: r.ID, ReceivedAt: r.ReceivedAt}, Reference: r.ClientReference,
		}
	}
	return out, err
}

func (s *Store) Held(ctx context.Context, tenantID uuid.UUID, after *portlc.HandoverCursor, limit int) ([]lifecycle.Handover, error) {
	at, id := cursorArgs(after)
	return s.many(ctx, func(q *sqlcgen.Queries) ([]sqlcgen.Handover, error) {
		return q.ListHeldHandovers(ctx, sqlcgen.ListHeldHandoversParams{
			TenantID: tenantID, AfterReceivedAt: at, AfterID: id, PageLimit: int32(limit), //nolint:gosec // a page size
		})
	})
}

func (s *Store) Reopenable(ctx context.Context, tenantID uuid.UUID, after *portlc.HandoverCursor, limit int) ([]lifecycle.Handover, error) {
	at, id := cursorArgs(after)
	return s.many(ctx, func(q *sqlcgen.Queries) ([]sqlcgen.Handover, error) {
		return q.ListReopenableHandovers(ctx, sqlcgen.ListReopenableHandoversParams{
			TenantID: tenantID, AfterDecidedAt: at, AfterID: id, PageLimit: int32(limit), //nolint:gosec // a page size
		})
	})
}

func cursorArgs(after *portlc.HandoverCursor) (pgtype.Timestamptz, pgtype.UUID) {
	if after == nil {
		return pgtype.Timestamptz{}, pgtype.UUID{}
	}
	return pg.Timestamp(&after.At), pg.UUID(&after.ID)
}

func (s *Store) Attach(ctx context.Context, tenantID, id uuid.UUID, to portlc.NewTenderLink) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.AttachHandover(ctx, sqlcgen.AttachHandoverParams{TenderID: pg.UUID(&to.TenderID), SubjectID: pg.UUID(&to.By), TenantID: tenantID, ID: id})
	})
}

func (s *Store) RecordNewTender(ctx context.Context, tenantID, id uuid.UUID, to portlc.NewTenderLink) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.RecordHandoverAsNewTender(ctx, sqlcgen.RecordHandoverAsNewTenderParams{
			TenderID: pg.UUID(&to.TenderID), SubjectID: pg.UUID(&to.By), TenantID: tenantID, ID: id,
		})
	})
}

func (s *Store) Reject(ctx context.Context, tenantID, id, by uuid.UUID) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.RejectHandover(ctx, sqlcgen.RejectHandoverParams{SubjectID: pg.UUID(&by), TenantID: tenantID, ID: id})
	})
}

func (s *Store) Expire(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error) {
	return s.one(ctx, func(q *sqlcgen.Queries) (sqlcgen.Handover, error) {
		return q.ExpireHandover(ctx, sqlcgen.ExpireHandoverParams{TenantID: tenantID, ID: id})
	})
}

func (s *Store) Reopen(ctx context.Context, tenantID, id uuid.UUID, holdDays int) (int, error) {
	var row sqlcgen.ReopenHandoverRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.ReopenHandover(ctx, sqlcgen.ReopenHandoverParams{HoldDays: int32(holdDays), TenantID: tenantID, ID: id}) //nolint:gosec // 1 to 365
		return e
	})
	// The handover and document triggers raise their refusals as exceptions (LLD §7.1.18 step 4).
	if code := pgcommon.SQLState(err); code == "P0001" || code == "23514" {
		return 0, lifecycle.ErrReopenRefused
	}
	if err == nil && row.HandoversReopened == 0 {
		return 0, lifecycle.ErrReopenRefused
	}
	return int(row.VersionsRestored), err
}

func (s *Store) Protected(ctx context.Context, tenantID, id uuid.UUID, ciphertext string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetHandoverProtected(ctx, sqlcgen.SetHandoverProtectedParams{Protected: pg.Text(&ciphertext), TenantID: tenantID, ID: id})
	})
}

func (s *Store) TenderMailLinks(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.MailLinkCount, error) {
	var rows []sqlcgen.CountTenderMailLinksRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.CountTenderMailLinks(ctx, sqlcgen.CountTenderMailLinksParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)})
		return e
	})
	out := make([]lifecycle.MailLinkCount, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.MailLinkCount{HandoverID: r.ID, Outstanding: int(r.Outstanding)}
	}
	return out, err
}

func (s *Store) ReadyToClear(ctx context.Context, limit int) ([]lifecycle.Handover, error) {
	var rows []sqlcgen.ListHandoversReadyToClearRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListHandoversReadyToClear(ctx, int32(limit)) //nolint:gosec // a batch size
		return e
	})
	out := make([]lifecycle.Handover, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.Handover{ID: r.ID, TenantID: r.TenantID}
	}
	return out, err
}

func (s *Store) ClearText(ctx context.Context, id uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error { return q.ClearHandoverText(ctx, id) })
}

func (s *Store) ClaimExpired(ctx context.Context, limit int) ([]lifecycle.Handover, error) {
	var rows []sqlcgen.ClaimExpiredHandoversRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimExpiredHandovers(ctx, int32(limit)) //nolint:gosec // a batch size
		return e
	})
	out := make([]lifecycle.Handover, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.Handover{ID: r.HandoverID, TenantID: r.TenantID}
	}
	return out, err
}
