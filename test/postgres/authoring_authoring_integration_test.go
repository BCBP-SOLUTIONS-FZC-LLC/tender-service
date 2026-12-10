//go:build integration

package postgres_test

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

// faultyAuthoringDeps wraps every dependency of the Authoring service that d sets, so that the armed call fails.
func faultyAuthoringDeps(f *armedFaults, d svcauth.Deps) svcauth.Deps {
	c := f.ctrl
	if d.Tx != nil {
		d.Tx = faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), d.Tx)
	}
	if d.Store != nil {
		d.Store = faulty[portauth.Store](f, "Store", authoringmocks.NewMockStore(c), d.Store)
	}
	if d.Reads != nil {
		d.Reads = faulty[portauth.ReadStore](f, "Reads", authoringmocks.NewMockReadStore(c), d.Reads)
	}
	if d.Tenders != nil {
		d.Tenders = faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), d.Tenders)
	}
	if d.Engine != nil {
		d.Engine = faulty[portlc.WorkflowEngine](f, "Engine", lifecyclemocks.NewMockWorkflowEngine(c), d.Engine)
	}
	if d.Steps != nil {
		d.Steps = faulty[portlc.StepActions](f, "Steps", lifecyclemocks.NewMockStepActions(c), d.Steps)
	}
	if d.Catalog != nil {
		d.Catalog = faulty[portlc.WorkflowCatalog](f, "Catalog", lifecyclemocks.NewMockWorkflowCatalog(c), d.Catalog)
	}
	if d.Failures != nil {
		d.Failures = faulty[portlc.FailureRecorder](f, "Failures", lifecyclemocks.NewMockFailureRecorder(c), d.Failures)
	}
	if d.Grants != nil {
		d.Grants = faulty[port.Grants](f, "Grants", mocks.NewMockGrants(c), d.Grants)
	}
	if d.Artifacts != nil {
		d.Artifacts = faulty[portauth.Artifacts](f, "Artifacts", authoringmocks.NewMockArtifacts(c), d.Artifacts)
	}
	if d.Keys != nil {
		d.Keys = faulty[portauth.KeySupplier](f, "Keys", authoringmocks.NewMockKeySupplier(c), d.Keys)
	}
	if d.Terms != nil {
		d.Terms = faulty[portauth.GapTerms](f, "Terms", authoringmocks.NewMockGapTerms(c), d.Terms)
	}
	if d.Profiles != nil {
		d.Profiles = faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), d.Profiles)
	}
	if d.Objects != nil {
		d.Objects = faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), d.Objects)
	}
	if d.Crypto != nil {
		d.Crypto = faulty[port.Encrypter](f, "Crypto", mocks.NewMockEncrypter(c), d.Crypto)
	}
	if d.Cache != nil {
		d.Cache = faulty[port.Cache](f, "Cache", mocks.NewMockCache(c), d.Cache)
	}
	if d.Evidence != nil {
		d.Evidence = faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), d.Evidence)
	}
	if d.Outbox != nil {
		d.Outbox = faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), d.Outbox)
	}
	if d.Generation != nil {
		d.Generation = faulty[portauth.Generation](f, "Generation", authoringmocks.NewMockGeneration(c), d.Generation)
	}
	if d.Principals != nil {
		d.Principals = faulty[portauth.Principals](f, "Principals", authoringmocks.NewMockPrincipals(c), d.Principals)
	}
	if d.Entitlements != nil {
		d.Entitlements = faulty[port.EntitlementSource](f, "Entitlements", mocks.NewMockEntitlementSource(c), d.Entitlements)
	}
	return d
}

// failing rebuilds the service of the environment on dependencies that fail at the armed call.
func (e *authoringEnv) failing(f *armedFaults) *svcauth.Authoring {
	return svcauth.New(faultyAuthoringDeps(f, e.deps))
}
