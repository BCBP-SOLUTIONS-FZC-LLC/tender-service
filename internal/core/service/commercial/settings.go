package commercial

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
	// Crypto seals and opens the reason of a waiver (§3.10).
	Crypto port.Encrypter
	// Outbox carries TenderTenantExchangeRatesChanged in the update's transaction (§7.6.14 step 20).
	Outbox port.Outbox
	// Roles is the Catalog roles read a limit's tenant role is checked against (§7.6.14 step 8).
	Roles port.TenantRoles
	Log   port.Logger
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

// standardBidCostKeys are the keys a tenant's own category may not take (§7.6.14 step 18).
func standardBidCostKeys() []string {
	keys := make([]string, 0, len(lifecycle.StandardBidCostCategories))
	for _, c := range lifecycle.StandardBidCostCategories {
		keys = append(keys, string(c))
	}
	return keys
}

// Get reads the row for a Tenant Admin, a Tender Admin or a Contracts member (§5.2.6.7.1). The approval limits are
// left empty for a caller who is neither a Tenant Admin nor a Tender Admin, as the approval-limits route refuses them.
func (s *Settings) Get(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	row, err := s.read(ctx, id)
	if err != nil {
		return commercial.Settings{}, err
	}
	return s.withReason(ctx, id, row)
}

func (s *Settings) read(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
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

// withReason shows the open waiver's reason to a Tenant Admin only (§7.6.14 step 5). A waiver whose reason an erasure
// replaced with a tombstone shows none.
func (s *Settings) withReason(ctx context.Context, id identity.Identity, row commercial.Settings) (commercial.Settings, error) {
	if !id.IsTenantAdmin() || row.TwoPersonRuleWaiverID == nil {
		return row, nil
	}
	w, err := s.d.Store.Waiver(ctx, id.TenantID, *row.TwoPersonRuleWaiverID)
	if err != nil {
		return row, err
	}
	plain, err := s.d.Crypto.Decrypt(ctx, id.TenantID, []port.Protected{{Table: commercial.TableWaiver, RowID: w.ID, Ciphertext: w.Protected}})
	if err != nil {
		return row, err
	}
	row.TwoPersonRuleOffReason, err = commercial.OpenReason(plain[0])
	return row, err
}

// Limits reads the row for a Tenant Admin or a Tender Admin and compares the limits' tenant roles with the Catalog
// (§5.2.6.7.3).
func (s *Settings) Limits(ctx context.Context, id identity.Identity) (commercial.Settings, commercial.RoleCheck, error) {
	row, err := s.adminRead(ctx, id)
	if err != nil {
		return commercial.Settings{}, commercial.RoleCheck{}, err
	}
	return row, s.roleCheck(ctx, id.TenantID, row.ApprovalLimits), nil
}

func (s *Settings) adminRead(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	if !id.IsTenantAdmin() && !id.HasRole(identity.RoleTenderAdmin) {
		return commercial.Settings{}, errcode.New(errcode.RoleInsufficient, "")
	}
	return s.load(ctx, id.TenantID)
}

// roleCheck names, after the settings are read and outside any transaction, the roles that no longer qualify (§7.6.14
// step 8a). A failed read leaves the limits unchecked and does not fail the route.
func (s *Settings) roleCheck(ctx context.Context, tenantID uuid.UUID, limits []commercial.ApprovalLimit) commercial.RoleCheck {
	var codes []string
	for _, l := range limits {
		if l.ApproverRole != nil {
			codes = append(codes, *l.ApproverRole)
		}
	}
	if len(codes) == 0 {
		return commercial.RoleCheck{Checked: true}
	}
	roles, err := s.d.Roles.Roles(ctx, tenantID)
	if err != nil {
		return commercial.RoleCheck{}
	}
	slices.Sort(codes)
	out := commercial.RoleCheck{Checked: true}
	for _, code := range slices.Compact(codes) {
		if reason := roleReason(roles, code); reason != "" {
			out.Warnings = append(out.Warnings, commercial.RoleWarning{ApproverRole: code, Reason: reason})
		}
	}
	return out
}

// roleReason is why the role cannot be named in a limit, the first that applies, or empty when it can.
func roleReason(roles map[string]port.TenantRole, code string) string {
	r, ok := roles[code]
	switch {
	case !ok:
		return commercial.RoleNotFound
	case !r.Active:
		return commercial.RoleRetired
	case !r.Assignable:
		return commercial.RoleNotAssignable
	}
	return ""
}

// Positions reads the row for a Tender Admin, a Tenant Admin or a Contracts member (§5.2.6.7.5).
func (s *Settings) Positions(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	return s.read(ctx, id)
}

// Update changes the scalar settings; only a Tenant Admin does (§7.6.14 step 2).
func (s *Settings) Update(ctx context.Context, id identity.Identity, version int64, p commercial.SettingsPatch) (commercial.Settings, error) {
	if !id.IsTenantAdmin() {
		return commercial.Settings{}, errcode.New(errcode.RoleInsufficient, "")
	}
	var refuse func(commercial.Settings) []errcode.FieldError
	if p.SetsRuleOff() || p.BidCostCategories != nil {
		// The reason and the bid cost list are judged against the locked row, so they are checked inside the transaction.
		refuse = func(cur commercial.Settings) []errcode.FieldError {
			bad := p.Check()
			if p.SetsRuleOff() {
				bad = append(bad, p.CheckReason(cur)...)
			}
			return append(bad, p.CheckBidCostCategories(cur, standardBidCostKeys())...)
		}
	} else if bad := p.Check(); len(bad) > 0 {
		return commercial.Settings{}, errcode.New(errcode.SettingOutOfRange, "").WithFields(bad...)
	}
	// The key service is a peer, so the reason is sealed before the transaction opens and opened after it commits
	// (LLD §17.1 rule 4). A sealed value the locked row does not need is dropped.
	var sealed *sealedWaiver
	if p.SetsRuleOff() && len(p.Check()) == 0 && len(p.CheckReason(commercial.Settings{TwoPersonRule: true})) == 0 {
		w, err := s.sealWaiver(ctx, id, *p.TwoPersonRuleOffReason)
		if err != nil {
			return commercial.Settings{}, err
		}
		sealed = &w
	}
	showReason := false
	out, err := s.change(ctx, id, version, refuse, func(ctx context.Context, cur commercial.Settings) (commercial.Settings, []string, error) {
		changed := p.Changed(cur)
		if len(changed) == 0 {
			showReason = true
			return cur, nil, nil
		}
		step, err := s.waiverStep(ctx, id, cur, p, changed, sealed)
		if err != nil {
			return cur, nil, err
		}
		updated, err := s.d.Store.UpdateScalars(ctx, id.TenantID, version, step)
		if err != nil {
			return updated, changed, err
		}
		if step.WaiverID != nil {
			updated.TwoPersonRuleOffReason = p.TwoPersonRuleOffReason
			return updated, changed, nil
		}
		showReason = true
		return updated, changed, nil
	})
	if err != nil || !showReason {
		return out, err
	}
	shown, err := s.withReason(ctx, id, out)
	if err == nil {
		return shown, nil
	}
	// The write is committed, so the answer leaves the reason out instead of failing it.
	s.d.Log.Warn("waiver reason left out of a settings answer", map[string]any{"tenant_id": id.TenantID, "error": err.Error()})
	return out, nil
}

// sealedWaiver is a waiver id with the reason sealed for it.
type sealedWaiver struct {
	id        uuid.UUID
	protected string
}

func (s *Settings) sealWaiver(ctx context.Context, id identity.Identity, reason string) (sealedWaiver, error) {
	w := sealedWaiver{id: s.newID()}
	plain, err := commercial.SealReason(reason)
	if err != nil {
		return w, err
	}
	w.protected, err = s.d.Crypto.Encrypt(ctx, id.TenantID, commercial.TableWaiver, w.id, plain)
	return w, err
}

// waiverStep opens a waiver when the patch switches the rule off and closes the open one when it switches the rule on,
// in the update's transaction (§7.6.14 step 5). sealed carries the reason sealed before the transaction.
func (s *Settings) waiverStep(ctx context.Context, id identity.Identity, cur commercial.Settings, p commercial.SettingsPatch, changed []string, sealed *sealedWaiver) (commercial.SettingsPatch, error) {
	if !slices.Contains(changed, commercial.SettingTwoPersonRule) {
		return p, nil
	}
	if cur.TwoPersonRule {
		w := commercial.Waiver{ID: sealed.id, TenantID: id.TenantID, SwitchedOffAt: s.now(), SwitchedOffBy: id.UserID, Protected: sealed.protected}
		p.WaiverID = &w.ID
		return p, s.d.Store.OpenWaiver(ctx, w)
	}
	p.ClearWaiver = true
	return p, s.d.Store.CloseWaiver(ctx, id.TenantID, *cur.TwoPersonRuleWaiverID, s.now())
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
		roles, err := s.unknownRoles(ctx, id.TenantID, limits)
		if err != nil {
			return commercial.Settings{}, err
		}
		bad = append(bad, roles...)
	}
	if len(bad) > 0 {
		return commercial.Settings{}, errcode.New(errcode.ApprovalLimitInvalid, "").WithFields(bad...)
	}
	return s.replace(ctx, id, version, commercial.SettingApprovalLimits, func(cur commercial.Settings) (commercial.Settings, error) {
		cur.ApprovalLimits = limits
		return cur, nil
	}, func(ctx context.Context) (commercial.Settings, error) {
		return s.d.Store.ReplaceLimits(ctx, id.TenantID, version, limits)
	})
}

// Rates reads the row for a Tenant Admin or a Tender Admin (§5.2.6.7.7).
func (s *Settings) Rates(ctx context.Context, id identity.Identity) (commercial.Settings, error) {
	return s.adminRead(ctx, id)
}

// PutRates replaces the exchange rates. They are judged against the locked row, because each converts into its base
// currency (§7.6.14 step 19).
func (s *Settings) PutRates(ctx context.Context, id identity.Identity, version int64, rates []commercial.ExchangeRate) (commercial.Settings, error) {
	if !id.IsTenantAdmin() {
		return commercial.Settings{}, errcode.New(errcode.RoleInsufficient, "")
	}
	return s.replace(ctx, id, version, commercial.SettingExchangeRates, func(cur commercial.Settings) (commercial.Settings, error) {
		if bad := commercial.CheckRates(rates, cur.BaseCurrency, s.now()); len(bad) > 0 {
			return cur, errcode.New(errcode.ExchangeRateInvalid, "").WithFields(bad...)
		}
		cur.ExchangeRates = rates
		return cur, nil
	}, func(ctx context.Context) (commercial.Settings, error) {
		return s.d.Store.ReplaceRates(ctx, id.TenantID, version, rates)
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
	return s.replace(ctx, id, version, commercial.SettingContractPositions, func(cur commercial.Settings) (commercial.Settings, error) {
		cur.ContractPositions = positions
		return cur, nil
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

// unknownRoles names the limits whose tenant role is not an active, assignable role of the tenant in the Catalog roles
// read. A failed read refuses the list, so no role passes unchecked (§7.6.14 step 8, §16.7 rule 8).
func (s *Settings) unknownRoles(ctx context.Context, tenantID uuid.UUID, limits []commercial.ApprovalLimit) ([]errcode.FieldError, error) {
	if !slices.ContainsFunc(limits, func(l commercial.ApprovalLimit) bool { return l.ApproverRole != nil }) {
		return nil, nil
	}
	roles, err := s.d.Roles.Roles(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	refusals := map[string]string{
		commercial.RoleNotFound:      "is not a role of the tenant",
		commercial.RoleRetired:       "is a retired role",
		commercial.RoleNotAssignable: "is a role that cannot be assigned",
	}
	var bad []errcode.FieldError
	for i, l := range limits {
		if l.ApproverRole == nil {
			continue
		}
		if reason := roleReason(roles, *l.ApproverRole); reason != "" {
			bad = append(bad, errcode.FieldError{Field: commercial.FieldAt("limits", i, "approver_role"), Message: refusals[reason]})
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

// replace changes one list of the row: a list equal to the stored one changes nothing and appends nothing (§7.6.14 step
// 12). with puts the list into the locked row, or refuses it.
func (s *Settings) replace(ctx context.Context, id identity.Identity, version int64, setting string, with func(commercial.Settings) (commercial.Settings, error),
	write func(context.Context) (commercial.Settings, error),
) (commercial.Settings, error) {
	return s.change(ctx, id, version, nil, func(ctx context.Context, cur commercial.Settings) (commercial.Settings, []string, error) {
		was, err := cur.ValueHash(setting)
		if err != nil {
			return cur, nil, err
		}
		changed, err := with(cur)
		if err != nil {
			return cur, nil, err
		}
		next, err := changed.ValueHash(setting)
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
// refuses a value that breaks its range given the locked row, then a stale record version, and appends one
// TenantSettingChanged for each setting the write changed (§7.6.14 step 3).
func (s *Settings) change(ctx context.Context, id identity.Identity, version int64, refuse func(commercial.Settings) []errcode.FieldError,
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
		if refuse != nil {
			if bad := refuse(cur); len(bad) > 0 {
				return errcode.New(errcode.SettingOutOfRange, "").WithFields(bad...)
			}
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
		if slices.Contains(changed, commercial.SettingBaseCurrency) || slices.Contains(changed, commercial.SettingExchangeRates) {
			// The Tender Reporting Service converts with the company's own rates (§7.6.14 step 20, §6.2.1.37).
			if err := s.d.Outbox.Enqueue(ctx, port.Event{
				Type: commercial.EventExchangeRatesChanged, TenantID: id.TenantID, OrderingKey: id.TenantID, Subject: id.TenantID.String(),
				Payload: commercial.ExchangeRatesChangedEvent(updated.BaseCurrency, updated.ExchangeRates, updated.RecordVersion, at),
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
