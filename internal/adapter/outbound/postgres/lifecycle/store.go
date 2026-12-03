// Package lifecycle is the PostgreSQL store of the lifecycle module.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Store implements portlc.Store. A call joins the transaction ctx carries, or
// takes a pooled connection for a read outside one.
type Store struct {
	pool *pgcommon.Pool
}

// NewStore returns the store.
func NewStore(pool *pgcommon.Pool) *Store { return &Store{pool: pool} }

func (s *Store) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	return pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
}

// Insert inserts a Tender in state received (§7.1.1 step 5).
func (s *Store) Insert(ctx context.Context, id, tenantID uuid.UUID, in lifecycle.NewTender, receivedAt time.Time) (lifecycle.Tender, error) {
	value, err := pg.Numeric(in.EstimatedValue)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("estimated value: %w", err)
	}
	issue, err := pg.Date(in.ExpectedIssueDate)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("expected issue date: %w", err)
	}
	var row sqlcgen.Tender
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertTender(ctx, sqlcgen.InsertTenderParams{
			ID: id, TenantID: tenantID, Title: in.Title, ClientID: pg.UUID(in.ClientID),
			ClientReference: pg.Text(in.ClientReference), ReissuesTenderID: pg.UUID(in.ReissuesTenderID),
			ExpectedIssueDate: issue, EstimatedValue: value, EstimatedValueCurrency: pg.Text(in.EstimatedValueCurrency),
			BdOwnerUserID: pg.UUID(in.BDOwnerUserID), WinProbabilityPct: pg.Int2(in.WinProbabilityPct),
			Sector: pg.Text(in.Sector), Region: pg.Text(in.Region), ReceivedAt: receivedAt,
		})
		return e
	})
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("insert tender: %w", err)
	}
	return tender(row), nil
}

// Get reads one Tender.
func (s *Store) Get(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTender(ctx, sqlcgen.GetTenderParams{TenantID: tenantID, ID: id})
		return e
	})
	return result(row, err, lifecycle.ErrNotFound)
}

// GetForUpdate reads and locks one Tender in the caller's transaction.
func (s *Store) GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenderForUpdate(ctx, sqlcgen.GetTenderForUpdateParams{TenantID: tenantID, ID: id})
		return e
	})
	return result(row, err, lifecycle.ErrNotFound)
}

// List reads one page of the Tender list.
func (s *Store) List(ctx context.Context, f portlc.ListFilter) ([]lifecycle.Tender, error) {
	var states []string
	for _, st := range f.States {
		states = append(states, string(st))
	}
	var rows []sqlcgen.ListTendersRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListTenders(ctx, sqlcgen.ListTendersParams{
			TenantID: f.TenantID, States: states, ClientID: pg.UUID(f.ClientID), BdOwnerUserID: pg.UUID(f.BDOwnerUserID),
			TitleContains: pg.Text(f.TitleContains), HasBroadStanding: f.BroadStanding, CallerDepartmentIds: pg.UUIDs(f.CallerDepartment),
			AfterReceivedAt: pg.Timestamp(f.AfterReceivedAt), AfterID: pg.UUID(f.AfterID), PageLimit: int32(f.Limit), //nolint:gosec // limit is 1..101
		})
		return e
	})
	if err != nil {
		return nil, fmt.Errorf("list tenders: %w", err)
	}
	out := make([]lifecycle.Tender, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.Tender{
			ID: r.ID, TenantID: f.TenantID, State: lifecycle.State(r.State), HeldFromState: held(r.HeldFromState),
			Title: r.Title, ClientID: pg.FromUUID(r.ClientID), ClientName: pg.FromText(r.ClientName),
			ClientReference: pg.FromText(r.ClientReference), Restricted: r.Restricted,
			SubmissionDeadline: pg.FromTimestamp(r.SubmissionDeadline), OfferValidUntil: pg.FromTimestamp(r.OfferValidUntil),
			EstimatedValue: pg.FromNumeric(r.EstimatedValue), EstimatedValueCurrency: pg.FromText(r.EstimatedValueCurrency),
			BDOwnerUserID: pg.FromUUID(r.BdOwnerUserID), WinProbabilityPct: pg.FromInt2(r.WinProbabilityPct),
			ReceivedAt: r.ReceivedAt, StateChangedAt: r.StateChangedAt, RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
		}
	}
	return out, nil
}

// UpdateMetadata applies a Tender edit, refused with ErrVersionConflict on a stale record_version.
func (s *Store) UpdateMetadata(ctx context.Context, tenantID, id uuid.UUID, p lifecycle.Patch) (lifecycle.Tender, error) {
	value, err := pg.Numeric(p.EstimatedValue.Value)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("estimated value: %w", err)
	}
	issue, err := pg.Date(p.ExpectedIssueDate.Value)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("expected issue date: %w", err)
	}
	var row sqlcgen.Tender
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpdateTenderMetadata(ctx, sqlcgen.UpdateTenderMetadataParams{
			Title:       pg.Text(p.Title),
			SetClientID: p.ClientID.Set, ClientID: pg.UUID(p.ClientID.Value),
			SetClientReference: p.ClientReference.Set, ClientReference: pg.Text(p.ClientReference.Value),
			SetSector: p.Sector.Set, Sector: pg.Text(p.Sector.Value),
			SetRegion: p.Region.Set, Region: pg.Text(p.Region.Value),
			SetExpectedIssueDate: p.ExpectedIssueDate.Set, ExpectedIssueDate: issue,
			SetEstimatedValue: p.EstimatedValue.Set, EstimatedValue: value, EstimatedValueCurrency: pg.Text(p.EstimatedValueCurrency.Value),
			SetBdOwnerUserID: p.BDOwnerUserID.Set, BdOwnerUserID: pg.UUID(p.BDOwnerUserID.Value),
			SetWinProbabilityPct: p.WinProbabilityPct.Set, WinProbabilityPct: pg.Int2(p.WinProbabilityPct.Value),
			TenantID: tenantID, ID: id, RecordVersion: p.RecordVersion,
		})
		return e
	})
	return result(row, err, lifecycle.ErrVersionConflict)
}

// UpdateBidCost sets the bid cost, refused with ErrVersionConflict on a stale record_version.
func (s *Store) UpdateBidCost(ctx context.Context, tenantID, id uuid.UUID, b lifecycle.BidCost) (lifecycle.Tender, error) {
	hours, err := pg.Numeric(b.Hours)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("hours: %w", err)
	}
	amount, err := pg.Numeric(b.Amount)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("amount: %w", err)
	}
	var row sqlcgen.Tender
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpdateTenderBidCost(ctx, sqlcgen.UpdateTenderBidCostParams{
			BidCostHours: hours, BidCostAmount: amount, BidCostCurrency: pg.Text(b.Currency),
			TenantID: tenantID, ID: id, RecordVersion: b.RecordVersion,
		})
		return e
	})
	return result(row, err, lifecycle.ErrVersionConflict)
}

// Move changes the state of a Tender still in from. The move trigger checks the
// move against state_transition.
func (s *Store) Move(ctx context.Context, tenantID, id uuid.UUID, from, to lifecycle.State) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.MoveTender(ctx, sqlcgen.MoveTenderParams{
			ToState: sqlcgen.TenderState(to), TenantID: tenantID, ID: id, FromState: sqlcgen.TenderState(from),
		})
		return e
	})
	return result(row, err, lifecycle.ErrStateChanged)
}

// Client reads the client copy a Tender names.
func (s *Store) Client(ctx context.Context, tenantID, clientID uuid.UUID) (portlc.Client, error) {
	var row sqlcgen.GetClientForTenderRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetClientForTender(ctx, sqlcgen.GetClientForTenderParams{TenantID: tenantID, ID: clientID})
		return e
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return portlc.Client{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return portlc.Client{}, fmt.Errorf("read client: %w", err)
	}
	return portlc.Client{ID: row.ID, Name: row.Name, Archived: row.ArchivedAt.Valid}, nil
}

// WorkingDepartments lists the owning and contributing departments of the
// Tender's Deliverables that are not abandoned.
func (s *Store) WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListWorkingDepartments(ctx, sqlcgen.ListWorkingDepartmentsParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	if err != nil {
		return nil, fmt.Errorf("list working departments: %w", err)
	}
	return out, nil
}

// LiveStages reads the Stages that have not ended, by Tender.
func (s *Store) LiveStages(ctx context.Context, tenantID uuid.UUID, tenderIDs []uuid.UUID) (map[uuid.UUID][]lifecycle.LiveStage, error) {
	out := map[uuid.UUID][]lifecycle.LiveStage{}
	if len(tenderIDs) == 0 {
		return out, nil
	}
	var rows []sqlcgen.ListLiveStagesForTendersRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListLiveStagesForTenders(ctx, sqlcgen.ListLiveStagesForTendersParams{TenantID: tenantID, TenderIds: pg.UUIDs(tenderIDs)})
		return e
	})
	if err != nil {
		return nil, fmt.Errorf("list live stages: %w", err)
	}
	for _, r := range rows {
		out[r.TenderID] = append(out[r.TenderID], lifecycle.LiveStage{
			ID: r.ID, TenderID: r.TenderID, Type: string(r.StageType), State: string(r.State),
			PackageID: pg.FromUUID(r.PackageID), WorkflowEnded: r.EngineEndedAt.Valid,
		})
	}
	return out, nil
}

func result(row sqlcgen.Tender, err error, noRows error) (lifecycle.Tender, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return lifecycle.Tender{}, noRows
	}
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("tender: %w", err)
	}
	return tender(row), nil
}

func held(s sqlcgen.NullTenderState) *lifecycle.State {
	if !s.Valid {
		return nil
	}
	st := lifecycle.State(s.TenderState)
	return &st
}

func tender(r sqlcgen.Tender) lifecycle.Tender {
	return lifecycle.Tender{
		ID: r.ID, TenantID: r.TenantID, State: lifecycle.State(r.State), HeldFromState: held(r.HeldFromState),
		Title: r.Title, ClientID: pg.FromUUID(r.ClientID), ClientReference: pg.FromText(r.ClientReference),
		ReissuesTenderID: pg.FromUUID(r.ReissuesTenderID), Restricted: r.Restricted,
		SharedDepartmentIDs: r.SharedDepartmentIds, DepartmentsVersion: r.DepartmentsVersion,
		SubmissionDeadline: pg.FromTimestamp(r.SubmissionDeadline), OfferValidUntil: pg.FromTimestamp(r.OfferValidUntil),
		ClarificationDeadline: pg.FromTimestamp(r.ClarificationDeadline), ContractExecutedOn: pg.FromDate(r.ContractExecutedOn),
		Sector: pg.FromText(r.Sector), Region: pg.FromText(r.Region),
		BidCostHours: pg.FromNumeric(r.BidCostHours), BidCostAmount: pg.FromNumeric(r.BidCostAmount),
		BidCostCurrency: pg.FromText(r.BidCostCurrency), ExpectedIssueDate: pg.FromDate(r.ExpectedIssueDate),
		EstimatedValue: pg.FromNumeric(r.EstimatedValue), EstimatedValueCurrency: pg.FromText(r.EstimatedValueCurrency),
		BDOwnerUserID: pg.FromUUID(r.BdOwnerUserID), WinProbabilityPct: pg.FromInt2(r.WinProbabilityPct),
		Regime: pg.FromText(r.Regime), Structure: pg.FromText(r.Structure),
		ReceivedAt: r.ReceivedAt, StateChangedAt: r.StateChangedAt, TerminalAt: pg.FromTimestamp(r.TerminalAt),
		RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}
