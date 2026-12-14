package sealing

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

const (
	roleCompiledOffer   = "compiled_offer"
	rolePackageList     = "package_list"
	stageBidPreparation = "bid_preparation"
)

// Returnable is a required returnable that is still outstanding.
type Returnable struct {
	Key  string
	Name string
	Mark string
}

// Checks is what the approver sees before approving a Deliverable (§7.4.12). Stale pricing is raised once the Commercial
// module's pricing reads are set (release phase 2); expired library citations are a release phase 2 effect and are always
// empty.
type Checks struct {
	IsCompiledOffer          bool
	ArtifactID               *uuid.UUID
	RenderedHash             *string
	PriceDecisionRequired    bool
	PriceDecisionID          *uuid.UUID
	PriceRestingOnSuperseded bool
	OutstandingReturnables   []Returnable
	StalePricing             []portcomm.StalePrice
	ExpiredCitations         []struct{}
}

// Satisfied is false while a required price decision is missing (§7.4.12 step 8).
func (c Checks) Satisfied() bool { return !c.PriceDecisionRequired || c.PriceDecisionID != nil }

// Checks lists the approval checks of a Deliverable (§5.2.4.2.4).
func (s *ArtifactService) Checks(ctx context.Context, id identity.Identity, tenderID, deliverableID uuid.UUID) (Checks, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false)
	if err != nil {
		return Checks{}, err
	}
	d, err := s.deliverable(ctx, id.TenantID, tenderID, deliverableID)
	if err != nil {
		return Checks{}, err
	}
	if !id.HasRole(roleTenderAdmin) && id.LevelIn(d.OwningDepartmentID) < identity.LevelReviewer {
		return Checks{}, errcode.New(errcode.RoleInsufficient, "")
	}
	return s.checks(ctx, id, t, d)
}

// checks runs 7.4.12 for a Deliverable already read, at the moment of the call.
func (s *ArtifactService) checks(ctx context.Context, id identity.Identity, t lifecycle.Tender, d authoring.Deliverable) (Checks, error) {
	out := Checks{OutstandingReturnables: []Returnable{}, StalePricing: []portcomm.StalePrice{}, ExpiredCitations: []struct{}{}}
	live, err := s.d.Store.Rendered(ctx, id.TenantID, d.ID)
	if err != nil && !errors.Is(err, sealing.ErrNotFound) {
		return out, err
	}
	if err == nil {
		out.ArtifactID, out.RenderedHash = &live.ID, &live.RenderedHash
	}
	role, err := s.d.Roles.DeliverableRole(ctx, id.TenantID, t.ID, d.ID)
	if err != nil {
		return out, err
	}
	if out.IsCompiledOffer = role.Role == roleCompiledOffer && role.StageType == stageBidPreparation; !out.IsCompiledOffer {
		return out, nil
	}
	if err := s.priceRule(ctx, id.TenantID, t, d, &out); err != nil {
		return out, err
	}
	out.OutstandingReturnables, err = s.outstandingReturnables(ctx, id, t.ID)
	return out, err
}

// priceRule applies the tenant's price limits to the Tender's value and latest score, and looks for the sealed price
// decision of the current offer round (§7.4.12 steps 3 to 5).
func (s *ArtifactService) priceRule(ctx context.Context, tenantID uuid.UUID, t lifecycle.Tender, d authoring.Deliverable, out *Checks) error {
	settings, err := s.d.Decisions.LimitSettings(ctx, tenantID)
	if err != nil {
		return err
	}
	risk, err := s.d.Decisions.LatestRiskProfile(ctx, tenantID, t.ID)
	if err != nil {
		return err
	}
	out.PriceDecisionRequired = priceLimitApplies(settings, t, risk)
	makes, err := s.d.Store.SealedRevisedOfferMakes(ctx, tenantID, t.ID)
	if err != nil {
		return err
	}
	price, err := s.d.Store.LatestSealedPriceDecision(ctx, tenantID, t.ID, d.ID, 1+makes)
	if err != nil {
		return err
	}
	var sealedAt *time.Time
	if price != nil {
		out.PriceDecisionID, sealedAt = &price.ID, &price.SealedAt
	}
	return s.pricingChecks(ctx, tenantID, t.ID, sealedAt, out)
}

// pricingChecks raises the stale-pricing check and the superseded-prices flag against the Deliverable's price decision of
// the round (§7.4.12 step 6). A price decision sealed at or after the latest price change clears both.
func (s *ArtifactService) pricingChecks(ctx context.Context, tenantID, tenderID uuid.UUID, decisionSealedAt *time.Time, out *Checks) error {
	if s.d.Pricing == nil {
		return nil
	}
	flags, err := s.d.Pricing.Flags(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	if stale := flags.Stale(decisionSealedAt); stale != nil {
		out.StalePricing = stale
	}
	out.PriceRestingOnSuperseded = flags.Superseded(decisionSealedAt)
	return nil
}

func (s *ArtifactService) outstandingReturnables(ctx context.Context, id identity.Identity, tenderID uuid.UUID) ([]Returnable, error) {
	_, fields, err := s.d.Returnables.Returnables(ctx, id, tenderID)
	if e, ok := errcode.As(err); ok && e.Code == errcode.KeyInformationNotFound {
		return []Returnable{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Returnable{}
	for i := range fields {
		if fields[i].Returnable() && fields[i].ReturnableStatus() == documents.ReturnableOutstanding {
			out = append(out, Returnable{Key: fields[i].Key, Name: fields[i].Key, Mark: documents.ReturnableOutstanding})
		}
	}
	return out, nil
}
