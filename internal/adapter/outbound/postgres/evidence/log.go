// Package evidence is the PostgreSQL evidence log of LLD §3.9 and §10.5.
package evidence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// Log implements port.EvidenceLog.
type Log struct{}

// NewLog returns the evidence log.
func NewLog() *Log { return &Log{} }

// CreateTenderChain inserts the head of a new Tender's chain (§10.5 rule 2).
func (l *Log) CreateTenderChain(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	err := sqlcgen.New(tx).InsertChainHead(ctx, sqlcgen.InsertChainHeadParams{TenantID: tenantID, ChainKey: tenderID})
	if err != nil {
		return fmt.Errorf("insert chain head: %w", err)
	}
	return nil
}

// Append locks the chain head, seals the draft after it and inserts the entry
// and its text row in the caller's transaction (§10.5 rule 4). The tenant
// chain's head does not exist before its first append; the chain trigger then
// inserts it, and a lost race surfaces as a serialization failure that the
// transactor re-runs (§10.5 rules 3 and 8).
func (l *Log) Append(ctx context.Context, d evidence.Draft) (evidence.Entry, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return evidence.Entry{}, postgres.ErrNoTx
	}
	q := sqlcgen.New(tx)
	head := evidence.Head{LastHash: evidence.ZeroHash}
	row, err := q.LockChainHead(ctx, sqlcgen.LockChainHeadParams{TenantID: d.TenantID, ChainKey: d.ChainKey})
	switch {
	case err == nil:
		head = evidence.Head{LastSeq: row.LastSeq, LastHash: row.LastHash}
	case !errors.Is(err, pgx.ErrNoRows):
		return evidence.Entry{}, fmt.Errorf("lock chain head: %w", err)
	}
	e, err := evidence.Seal(d, head)
	if err != nil {
		return evidence.Entry{}, err
	}
	if err := insert(ctx, q, e); err != nil {
		return evidence.Entry{}, err
	}
	return e, nil
}

func insert(ctx context.Context, q *sqlcgen.Queries, e evidence.Entry) error {
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return fmt.Errorf("encode payload: %w", err)
	}
	if payload == nil || string(payload) == "null" {
		payload = []byte("{}")
	}
	err = q.InsertEvidenceEntry(ctx, sqlcgen.InsertEvidenceEntryParams{
		ID: e.ID, TenantID: e.TenantID, OccurredAt: e.OccurredAt, ChainKey: e.ChainKey, Seq: e.Seq,
		EntryType: e.EntryType, ActorKind: sqlcgen.ActorKind(e.Actor.Kind), ActorSubjectID: e.Actor.SubjectID,
		ActorSubAtTime: text(e.Actor.SubAtTime), TraceID: text(e.TraceID), Payload: payload,
		CausedByEntryID: optionalUUID(e.CausedBy), PrevHash: e.PrevHash, Hash: e.Hash,
	})
	if err != nil {
		return refused(err, e)
	}
	if e.Text == nil {
		return nil
	}
	err = q.InsertEvidenceEntryText(ctx, sqlcgen.InsertEvidenceEntryTextParams{
		TenantID: e.TenantID, EntryID: e.ID, ChainKey: e.ChainKey, AuthorSubjectID: e.Text.AuthorSubjectID,
		TextSha256: e.Text.SHA256, Protected: e.Text.Protected,
	})
	if err != nil {
		return fmt.Errorf("insert entry text: %w", err)
	}
	return nil
}

// refused maps the chain trigger's refusal of a fork or gap to the fault of
// §10.5 rule 7. A serialization failure passes unchanged, so the transactor re-runs it.
func refused(err error, e evidence.Entry) error {
	if pgcommon.SQLState(err) == "P0001" {
		return errcode.Wrap(errcode.InternalError, "", err).
			With("chain_key", e.ChainKey.String()).With("seq", e.Seq)
	}
	return fmt.Errorf("insert evidence entry: %w", err)
}

func text(s string) pgtype.Text {
	return pgtype.Text{String: s, Valid: s != ""}
}

func optionalUUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}
