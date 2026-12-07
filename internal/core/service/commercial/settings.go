package commercial

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

type SettingsDeps struct {
	Tx          port.Transactor
	Store       portcomm.SettingsStore
	Tenders     portlc.TenderAccess
	Departments port.DepartmentDirectory
	Profiles    port.ProfileSource
	Evidence    port.EvidenceLog
}

// Settings reads and changes the tenant's settings row, its approval limits and its contract positions (§7.6.14).
type Settings struct {
	d     SettingsDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewSettings(d SettingsDeps) *Settings {
	return &Settings{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// Get reads the row for a Tenant Admin, a Tender Admin or a Contracts member (§5.2.6.7.1). The approval limits are
// left empty for a caller who is neither a Tenant Admin nor a Tender Admin, as the approval-limits route refuses them.
func (s *Settings) Get(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	if err := s.requireReader(ctx, id); err != nil {
		return commercial.Settings{}, err
	}
	row, err := s.load(ctx, id.TenantID)
	if err != nil {
		return commercial.Settings{}, err
	}
	if !id.IsTenantAdmin() && !id.HasRole(identity.RoleTenderAdmin) {
		row.ApprovalLimits = nil
	}
	return row, nil
}

// Limits reads the row for a Tenant Admin or a Tender Admin (§5.2.6.7.3).
func (s *Settings) Limits(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	if !id.IsTenantAdmin() && !id.HasRole(identity.RoleTenderAdmin) {
		return commercial.Settings{}, errcode.New(errcode.RoleInsufficient, "")
	}
	return s.load(ctx, id.TenantID)
}

// Positions reads the row for a Tender Admin, a Tenant Admin or a Contracts member (§5.2.6.7.5).
func (s *Settings) Positions(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	return s.Get(ctx, id)
}

// Update changes the scalar settings; only a Tenant Admin does (§7.6.14 step 2).
func (s *Settings) Update(ctx context.Context, id identity.Identity, version int64, p commercial.SettingsPatch) (commercial.Settings, error) {
	if !id.IsTenantAdmin() {
		return commercial.Settings{}, errcode.New(errcode.RoleInsufficient, "")
	}
	if bad := p.Check(); len(bad) > 0 {
		return commercial.Settings{}, errcode.New(errcode.SettingOutOfRange, "").WithFields(bad...)
	}
	return s.change(ctx, id, version, func(ctx context.Context, cur commercial.Settings) (commercial.Settings, []string, error) {
		changed := p.Changed(cur)
		if len(changed) == 0 {
			return cur, nil, nil
		}
		updated, err := s.d.Store.UpdateScalars(ctx, id.TenantID, version, p)
		return updated, changed, err
	})
}

// PutLimits replaces the approval limits. Each department a limit names is an active department of the tenant (§7.6.14 step 8).
func (s *Settings) PutLimits(ctx context.Context, id identity.Identity, version int64, limits []commercial.ApprovalLimit) (commercial.Settings, error) {
	if !id.IsTenantAdmin() {
		return commercial.Settings{}, errcode.New(errcode.RoleInsufficient, "")
	}
	bad := commercial.CheckLimits(limits)
	if len(bad) == 0 {
		var err error
		if bad, err = s.unknownDepartments(ctx, id.TenantID, limits); err != nil {
			return commercial.Settings{}, err
		}
	}
	if len(bad) > 0 {
		return commercial.Settings{}, errcode.New(errcode.ApprovalLimitInvalid, "").WithFields(bad...)
	}
	return s.replace(ctx, id, version, commercial.SettingApprovalLimits, func(cur commercial.Settings) commercial.Settings {
		cur.ApprovalLimits = limits
		return cur
	}, func(ctx context.Context) (commercial.Settings, error) {
		return s.d.Store.ReplaceLimits(ctx, id.TenantID, version, limits)
	})
}

// PutPositions replaces the contract positions. A Contracts approver or a Tenant Admin does, and each position names a
// field a factor of the profile's risk rules names (§7.6.14 steps 2 and 10).
func (s *Settings) PutPositions(ctx context.Context, id identity.Identity, version int64, positions []commercial.ContractPosition) (commercial.Settings, error) {
	if !id.IsTenantAdmin() {
		if err := s.d.Tenders.RequireContractsApprover(ctx, id); err != nil {
			return commercial.Settings{}, err
		}
	}
	bad := commercial.CheckPositions(positions)
	if len(bad) == 0 {
		var err error
		if bad, err = s.positionsWithoutRisk(ctx, id.TenantID, positions); err != nil {
			return commercial.Settings{}, err
		}
	}
	if len(bad) > 0 {
		return commercial.Settings{}, errcode.New(errcode.ContractPositionInvalid, "").WithFields(bad...)
	}
	return s.replace(ctx, id, version, commercial.SettingContractPositions, func(cur commercial.Settings) commercial.Settings {
		cur.ContractPositions = positions
		return cur
	}, func(ctx context.Context) (commercial.Settings, error) {
		return s.d.Store.ReplacePositions(ctx, id.TenantID, version, positions)
	})
}

func (s *Settings) requireReader(ctx context.Context, id identity.Identity) error {
	if id.IsTenantAdmin() || id.HasRole(identity.RoleTenderAdmin) {
		return nil
	}
	level, err := s.d.Tenders.ContractsLevel(ctx, id)
	if err != nil {
		return err
	}
	if level == identity.LevelNone {
		return errcode.New(errcode.RoleInsufficient, "")
	}
	return nil
}

// unknownDepartments names the limits whose department is not an active department of the tenant, read from Org and
// Membership; a failed read answers DEPARTMENTS_UNAVAILABLE.
func (s *Settings) unknownDepartments(ctx context.Context, tenantID uuid.UUID, limits []commercial.ApprovalLimit) ([]errcode.FieldError, error) {
	named := false
	for _, l := range limits {
		named = named || l.ApproverDepartmentID != nil
	}
	if !named {
		return nil, nil
	}
	active, err := s.d.Departments.Active(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var bad []errcode.FieldError
	for i, l := range limits {
		if _, ok := active[derefUUID(l.ApproverDepartmentID)]; l.ApproverDepartmentID != nil && !ok {
			bad = append(bad, errcode.FieldError{Field: commercial.FieldAt("limits", i, "approver_department_id"), Message: "is not an active department of the tenant"})
		}
	}
	return bad, nil
}

// positionsWithoutRisk names the positions whose field no factor of the tenant's profile names.
func (s *Settings) positionsWithoutRisk(ctx context.Context, tenantID uuid.UUID, positions []commercial.ContractPosition) ([]errcode.FieldError, error) {
	if len(positions) == 0 {
		return nil, nil
	}
	prof, err := s.d.Profiles.Latest(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var bad []errcode.FieldError
	for i, p := range positions {
		if !prof.CarriesRisk(p.FieldKey) {
			bad = append(bad, errcode.FieldError{Field: commercial.FieldAt("positions", i, "field_key"), Message: "is not a field that carries risk"})
		}
	}
	return bad, nil
}

// replace changes one list of the row: a list equal to the stored one changes nothing and appends nothing (§7.6.14 step 12).
func (s *Settings) replace(ctx context.Context, id identity.Identity, version int64, setting string, with func(commercial.Settings) commercial.Settings,
	write func(context.Context) (commercial.Settings, error),
) (commercial.Settings, error) {
	return s.change(ctx, id, version, func(ctx context.Context, cur commercial.Settings) (commercial.Settings, []string, error) {
		was, err := cur.ValueHash(setting)
		if err != nil {
			return cur, nil, err
		}
		next, err := with(cur).ValueHash(setting)
		if err != nil {
			return cur, nil, err
		}
		if was == next {
			return cur, nil, nil
		}
		updated, err := write(ctx)
		return updated, []string{setting}, err
	})
}

// change runs one write of the tenant's row in a transaction: it creates the row when the tenant has none, locks it,
// refuses a stale record version and appends one TenantSettingChanged for each setting the write changed.
func (s *Settings) change(ctx context.Context, id identity.Identity, version int64,
	mutate func(ctx context.Context, cur commercial.Settings) (commercial.Settings, []string, error),
) (commercial.Settings, error) {
	var out commercial.Settings
	err := s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.d.Store.Ensure(ctx, id.TenantID); err != nil {
			return err
		}
		cur, err := s.d.Store.SettingsForUpdate(ctx, id.TenantID)
		if err != nil {
			return err
		}
		if cur.RecordVersion != version {
			return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", cur.RecordVersion)
		}
		updated, changed, err := mutate(ctx, cur)
		if errors.Is(err, commercial.ErrNotFound) {
			return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", cur.RecordVersion)
		}
		if err != nil {
			return err
		}
		at := s.now()
		for _, setting := range changed {
			hash, err := updated.ValueHash(setting)
			if err != nil {
				return err
			}
			if _, err := s.d.Evidence.Append(ctx, evidence.Draft{
				ID: s.newID(), TenantID: id.TenantID, ChainKey: id.TenantID, OccurredAt: at, EntryType: commercial.EntrySettingChanged,
				Actor:   evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID},
				Payload: commercial.ChangedFacts(setting, updated.RecordVersion, hash), TraceID: id.RequestID,
			}); err != nil {
				return err
			}
		}
		out = updated
		return nil
	})
	return out, err
}

// load reads the row, creating it with the defaults on a tenant's first read (§7.6.14 step 1).
func (s *Settings) load(ctx context.Context, tenantID uuid.UUID) (commercial.Settings, error) {
	var out commercial.Settings
	err := s.d.Tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.d.Store.Ensure(ctx, tenantID); err != nil {
			return err
		}
		var err error
		out, err = s.d.Store.Settings(ctx, tenantID)
		return err
	})
	return out, err
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
