// Package lifecycle is the PostgreSQL store of the lifecycle module.
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

type Store struct {
	pool *pgcommon.Pool
}

func NewStore(pool *pgcommon.Pool) *Store { return &Store{pool: pool} }

func (s *Store) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	return pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
}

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

func (s *Store) Get(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTender(ctx, sqlcgen.GetTenderParams{TenantID: tenantID, ID: id})
		return e
	})
	return result(row, err, lifecycle.ErrNotFound)
}

func (s *Store) GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenderForUpdate(ctx, sqlcgen.GetTenderForUpdateParams{TenantID: tenantID, ID: id})
		return e
	})
	return result(row, err, lifecycle.ErrNotFound)
}

func (s *Store) SetClassification(ctx context.Context, tenantID, id uuid.UUID, regime, structure *string) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetTenderClassification(ctx, sqlcgen.SetTenderClassificationParams{
			SetRegime: regime != nil, Regime: pg.Text(regime), SetStructure: structure != nil, Structure: pg.Text(structure),
			TenantID: tenantID, ID: id,
		})
		return e
	})
	return result(row, err, lifecycle.ErrNotFound)
}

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
			TitleContains: pg.Text(likeLiteral(f.TitleContains)), HasBroadStanding: f.BroadStanding, CallerDepartmentIds: pg.UUIDs(f.CallerDepartment),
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

func (s *Store) UpdateBidCost(ctx context.Context, tenantID, id uuid.UUID, b lifecycle.BidCost) (lifecycle.Tender, error) {
	hours, err := pg.Numeric(b.Hours)
	if err != nil {
		return lifecycle.Tender{}, fmt.Errorf("hours: %w", err)
	}
	var row sqlcgen.Tender
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpdateTenderBidCost(ctx, sqlcgen.UpdateTenderBidCostParams{
			BidCostHours: hours, BidCostCurrency: pg.Text(b.Currency),
			TenantID: tenantID, ID: id, RecordVersion: b.RecordVersion,
		})
		return e
	})
	return result(row, err, lifecycle.ErrVersionConflict)
}

func (s *Store) BidCostItems(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.BidCostItem, error) {
	var rows []sqlcgen.ListBidCostItemsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListBidCostItems(ctx, sqlcgen.ListBidCostItemsParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	if err != nil {
		return nil, err
	}
	out := make([]lifecycle.BidCostItem, 0, len(rows))
	for _, r := range rows {
		if amount := pg.FromNumeric(r.Amount); amount != nil {
			out = append(out, lifecycle.BidCostItem{Category: lifecycle.BidCostCategory(r.Category), Amount: *amount})
		}
	}
	return out, nil
}

func (s *Store) SetBidCostItems(ctx context.Context, tenantID, tenderID uuid.UUID, changes map[lifecycle.BidCostCategory]*string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		for _, c := range slices.Sorted(maps.Keys(changes)) {
			amount := changes[c]
			if amount == nil {
				if err := q.DeleteBidCostItem(ctx, sqlcgen.DeleteBidCostItemParams{TenantID: tenantID, TenderID: tenderID, Category: string(c)}); err != nil {
					return err
				}
				continue
			}
			n, err := pg.Numeric(amount)
			if err != nil {
				return fmt.Errorf("category %s: %w", c, err)
			}
			if err := q.UpsertBidCostItem(ctx, sqlcgen.UpsertBidCostItemParams{TenantID: tenantID, TenderID: tenderID, Category: string(c), Amount: n}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) TenantBidCostCategories(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.TenantBidCostCategory, error) {
	return s.tenantCategories(ctx, func(q *sqlcgen.Queries) ([]byte, error) { return q.GetTenantBidCostCategories(ctx, tenantID) })
}

func (s *Store) ShareTenantBidCostCategories(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.TenantBidCostCategory, error) {
	return s.tenantCategories(ctx, func(q *sqlcgen.Queries) ([]byte, error) { return q.ShareTenantBidCostCategories(ctx, tenantID) })
}

func (s *Store) tenantCategories(ctx context.Context, read func(*sqlcgen.Queries) ([]byte, error)) ([]lifecycle.TenantBidCostCategory, error) {
	var raw []byte
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		raw, e = read(q)
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []lifecycle.TenantBidCostCategory
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("bid_cost_categories: %w", err)
	}
	return out, nil
}

func (s *Store) Move(ctx context.Context, tenantID, id uuid.UUID, from, to lifecycle.State) (lifecycle.Tender, error) {
	return s.move(ctx, tenantID, id, from, to, nil)
}

func (s *Store) MoveToContracted(ctx context.Context, tenantID, id uuid.UUID, from lifecycle.State, executedOn string) (lifecycle.Tender, error) {
	return s.move(ctx, tenantID, id, from, lifecycle.StateContracted, &executedOn)
}

func (s *Store) move(ctx context.Context, tenantID, id uuid.UUID, from, to lifecycle.State, executedOn *string) (lifecycle.Tender, error) {
	on, err := pg.Date(executedOn)
	if err != nil {
		return lifecycle.Tender{}, err
	}
	var row sqlcgen.Tender
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.MoveTender(ctx, sqlcgen.MoveTenderParams{
			ToState: sqlcgen.TenderState(to), ContractExecutedOn: on, TenantID: tenantID, ID: id, FromState: sqlcgen.TenderState(from),
		})
		return e
	})
	return result(row, err, lifecycle.ErrStateChanged)
}

func (s *Store) Client(ctx context.Context, tenantID, clientID uuid.UUID) (portlc.Client, error) {
	var row sqlcgen.GetClientForTenderRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetClientForTender(ctx, sqlcgen.GetClientForTenderParams{TenantID: tenantID, ID: clientID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return portlc.Client{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return portlc.Client{}, fmt.Errorf("read client: %w", err)
	}
	return portlc.Client{ID: row.ID, Name: row.Name, Sector: pg.FromText(row.Sector), Region: pg.FromText(row.Region),
		Archived: row.ArchivedAt.Valid}, nil
}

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
	if errors.Is(err, pgcommon.ErrNoRows) {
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
		Title: r.Title, ClientID: pg.FromUUID(r.ClientID), CollectionID: pg.FromUUID(r.CollectionID), ClientReference: pg.FromText(r.ClientReference),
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
		ReceivedAt: r.ReceivedAt, StateChangedAt: r.StateChangedAt, TerminalAt: pg.FromTimestamp(r.TerminalAt), LapseProposedAt: pg.FromTimestamp(r.LapseProposedAt),
		RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func (s *Store) SetStagesWanted(ctx context.Context, tenantID, tenderID uuid.UUID, posture lifecycle.Posture) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		switch posture {
		case lifecycle.PosturePaused:
			_, err = q.SetWantedPaused(ctx, sqlcgen.SetWantedPausedParams{TenantID: tenantID, TenderID: tenderID})
		case lifecycle.PostureRunning:
			_, err = q.SetWantedRunning(ctx, sqlcgen.SetWantedRunningParams{TenantID: tenantID, TenderID: tenderID})
		case lifecycle.PostureCancelled:
			err = fmt.Errorf("cancel goes through the Stage move, not the wanted posture")
		}
		return err
	})
}

func (s *Store) LockLiveStages(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.LiveStage, error) {
	var rows []sqlcgen.ListLiveStagesForClosingRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListLiveStagesForClosing(ctx, sqlcgen.ListLiveStagesForClosingParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	if err != nil {
		return nil, fmt.Errorf("lock live stages: %w", err)
	}
	out := make([]lifecycle.LiveStage, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.LiveStage{ID: r.ID, TenderID: tenderID, Type: string(r.StageType), State: string(r.State), PackageID: pg.FromUUID(r.PackageID)}
	}
	return out, nil
}

func (s *Store) MoveStage(ctx context.Context, tenantID, stageID uuid.UUID, from, to string) error {
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.MoveStage(ctx, sqlcgen.MoveStageParams{
			ToState: sqlcgen.StageState(to), TenantID: tenantID, ID: stageID, FromState: sqlcgen.StageState(from),
		})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.ErrStateChanged
	}
	return err
}

func (s *Store) CancelInstancesOfEndedStages(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.CancelInstancesOfEndedStages(ctx, sqlcgen.CancelInstancesOfEndedStagesParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
}

func (s *Store) CancelStageInstance(ctx context.Context, tenantID, stageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.CancelStageInstance(ctx, sqlcgen.CancelStageInstanceParams{TenantID: tenantID, ID: stageID})
	})
}

func (s *Store) PendingEngineCalls(ctx context.Context, tenantID, tenderID uuid.UUID) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountPendingEngineCalls(ctx, sqlcgen.CountPendingEngineCallsParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return int(n), err
}

func (s *Store) CountTowardLimit(ctx context.Context, tenantID uuid.UUID) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountTendersTowardLimit(ctx, tenantID)
		return e
	})
	return int(n), err
}

func (s *Store) IsLiveDocumentVersion(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error) {
	var live bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		live, e = q.IsLiveDocumentVersionOfTender(ctx, sqlcgen.IsLiveDocumentVersionOfTenderParams{TenantID: tenantID, ID: versionID, TenderID: pg.UUID(&tenderID)})
		return e
	})
	return live, err
}

// likeLiteral escapes the wildcards of a text matched with ILIKE ... ESCAPE '\'.
func likeLiteral(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(*s)
	return &v
}
