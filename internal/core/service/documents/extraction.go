package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	extractionJob     = "kti_extraction"
	extractionLimiter = "extraction"
	resultExtraction  = "extraction_request"
)

type ExtractionConfig struct {
	Batch  int
	Lease  time.Duration
	Window time.Duration
	Policy lifecycle.RetryPolicy
}

// unansweredAfter is the age at which a call with no Key Tender Information version gets a failure record (§7.2.18 step 14).
const unansweredAfter = 30 * time.Minute

// Extractions takes a person's extraction request and runs the extraction job (§7.2.18).
type Extractions struct {
	cfg          ExtractionConfig
	tx           port.Transactor
	tenders      portlc.TenderAccess
	requests     portlc.Extractions
	entitlements port.EntitlementSource
	profiles     port.ProfileSource
	keys         portdoc.KeyStore
	extractor    portdoc.Extractor
	failures     portlc.FailureRecorder
	writes       *write.Runner
	log          port.Logger
	metrics      port.Metrics
	limiter      *ratelimit.Limiter
	limit        ratelimit.Limit
	now          func() time.Time
}

type ExtractionDeps struct {
	Tx           port.Transactor
	Tenders      portlc.TenderAccess
	Requests     portlc.Extractions
	Entitlements port.EntitlementSource
	Profiles     port.ProfileSource
	Keys         portdoc.KeyStore
	Extractor    portdoc.Extractor
	Failures     portlc.FailureRecorder
	Writes       *write.Runner
	Log          port.Logger
}

func NewExtractions(cfg ExtractionConfig, d ExtractionDeps) *Extractions {
	return &Extractions{cfg: cfg, tx: d.Tx, tenders: d.Tenders, requests: d.Requests, entitlements: d.Entitlements,
		profiles: d.Profiles, keys: d.Keys, extractor: d.Extractor, failures: d.Failures, writes: d.Writes, log: d.Log, metrics: port.NopMetrics{}, now: time.Now}
}

func (x *Extractions) WithMetrics(m port.Metrics) *Extractions {
	x.metrics = m
	return x
}

// WithLimiter names the extraction limiter and its calls per user and per tenant (§14.5).
func (x *Extractions) WithLimiter(l *ratelimit.Limiter, lim ratelimit.Limit) *Extractions {
	x.limiter, x.limit = l, lim
	return x
}

// Request is a Tender Admin's request; it joins the coalesced call and answers its due time (§7.2.18 steps 2 to 5).
func (x *Extractions) Request(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID) (time.Time, error) {
	if !id.HasRole(identity.RoleTenderAdmin) {
		return time.Time{}, errcode.New(errcode.RoleInsufficient, "")
	}
	t, err := x.tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return time.Time{}, err
	}
	if _, done, err := x.writes.Replay(ctx, id.TenantID, key); err != nil {
		return time.Time{}, err
	} else if done {
		return x.replayDue(ctx, id.TenantID, tenderID)
	}
	if t.State.Closed() {
		return time.Time{}, errcode.New(errcode.TenderClosed, "")
	}
	ent, err := x.entitlements.Get(ctx, id.TenantID)
	if err != nil {
		return time.Time{}, err
	}
	if !ent.Active() {
		return time.Time{}, errcode.New(errcode.TenantNotActive, "")
	}
	if err := x.limiter.Allow(ctx, id.TenantID, id.UserID, extractionLimiter, x.limit); err != nil {
		return time.Time{}, err
	}
	var due time.Time
	_, replayed, err := x.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		t, err := x.tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if t.State.Closed() {
			return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
		}
		if due, err = x.requests.Request(ctx, id.TenantID, tenderID, x.cfg.Window); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 202, Type: resultExtraction, ID: tenderID}, nil
	})
	if err != nil || !replayed {
		return due, err
	}
	return x.replayDue(ctx, id.TenantID, tenderID)
}

// replayDue answers the pending due time, or now once the call has been made.
func (x *Extractions) replayDue(ctx context.Context, tenantID, tenderID uuid.UUID) (time.Time, error) {
	pending, err := x.requests.Due(ctx, tenantID, tenderID)
	if err != nil || pending == nil {
		return x.now(), err
	}
	return *pending, nil
}

// RunOnce claims the Tenders whose extraction is due and calls the generation subsystem for each.
func (x *Extractions) RunOnce(ctx context.Context) (int, error) {
	claims, err := x.requests.Claim(ctx, x.cfg.Batch, x.cfg.Lease)
	if err != nil {
		return 0, err
	}
	port.FullBatch(ctx, len(claims), x.cfg.Batch)
	for _, c := range claims {
		if err := x.process(ctx, c); err != nil {
			x.log.Error("extraction call failed", map[string]any{
				"workload": extractionJob, "tenant_id": c.TenantID.String(), "tender_id": c.TenderID.String(), "error": err.Error(),
			})
		}
		port.Tick(ctx)
	}
	return len(claims), x.flagUnanswered(ctx)
}

// flagUnanswered records a failure for each call that produced no version within the bound (§7.2.18 step 14).
func (x *Extractions) flagUnanswered(ctx context.Context) error {
	late, err := x.requests.Unanswered(ctx, x.cfg.Batch, unansweredAfter)
	if err != nil {
		return err
	}
	for _, c := range late {
		tender := c.TenderID
		err := x.inTenant(ctx, c, func(ctx context.Context) error {
			return x.failures.Record(ctx, portlc.TerminalFailure{
				TenantID: c.TenantID, TenderID: &tender, Operation: extractionJob, SubjectID: &tender,
				Inputs:   map[string]any{"tender_id": c.TenderID, "called_at": c.ClaimedAt.UTC().Format(time.RFC3339Nano)},
				Attempts: 1, ErrorCode: "EXTRACTION_UNANSWERED", At: x.now(),
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (x *Extractions) process(ctx context.Context, c portlc.ExtractionClaim) error {
	call, skip, err := x.prepare(ctx, c)
	if err != nil {
		return x.fail(ctx, c, err)
	}
	if skip {
		x.counted(ctx, port.ItemSkipped)
		return x.inTenant(ctx, c, func(ctx context.Context) error { return x.requests.Clear(ctx, c.TenantID, c.TenderID) })
	}
	err = x.extractor.StartExtraction(ctx, call)
	if err == nil {
		x.metrics.ExtractionCall("accepted")
		return x.inTenant(ctx, c, func(ctx context.Context) error {
			return x.requests.Called(ctx, c.TenantID, c.TenderID, c.ClaimedAt, call.TriggerVersion, x.cfg.Window)
		})
	}
	refusal, refused := errcode.As(err)
	if !refused {
		return x.fail(ctx, c, err)
	}
	if refusal.Code == errcode.TenderClosed || refusal.Code == errcode.TenantNotActive {
		x.counted(ctx, port.ItemSkipped)
		x.log.Warn("extraction call refused", map[string]any{
			"workload": extractionJob, "tenant_id": c.TenantID.String(), "tender_id": c.TenderID.String(), "error": err.Error(),
		})
		return x.inTenant(ctx, c, func(ctx context.Context) error { return x.requests.Clear(ctx, c.TenantID, c.TenderID) })
	}
	x.counted(ctx, port.ItemTerminal)
	return x.inTenant(ctx, c, func(ctx context.Context) error {
		if err := x.recordTerminal(ctx, c, 1, refusalCode(err)); err != nil {
			return err
		}
		return x.requests.Clear(ctx, c.TenantID, c.TenderID)
	})
}

// refusalCode names a refusal by the code the generation subsystem answered, else by the Tender code.
func refusalCode(err error) string {
	var peerCoded interface{ PeerCode() string }
	if errors.As(err, &peerCoded) {
		return peerCoded.PeerCode()
	}
	return codeOf(err)
}

func (x *Extractions) recordTerminal(ctx context.Context, c portlc.ExtractionClaim, attempts int, code string) error {
	tender := c.TenderID
	return x.failures.Record(ctx, portlc.TerminalFailure{
		TenantID: c.TenantID, TenderID: &tender, Operation: extractionJob, SubjectID: &tender,
		Inputs: map[string]any{"tender_id": c.TenderID}, Attempts: attempts, ErrorCode: code, At: x.now(),
	})
}

// prepare reads what the call needs. skip is true for a closed Tender, an inactive tenant or a profile
// with no extraction schema, whose due time is cleared without a call (§7.2.18 steps 7 and 12).
func (x *Extractions) prepare(ctx context.Context, c portlc.ExtractionClaim) (portdoc.ExtractionCall, bool, error) {
	var t lifecycle.Tender
	var docs, depts []uuid.UUID
	err := x.inTenant(ctx, c, func(ctx context.Context) error {
		var err error
		if t, err = x.tenders.Lock(ctx, c.TenantID, c.TenderID); err != nil || t.State.Closed() {
			return err
		}
		if docs, err = x.keys.IndexedVersions(ctx, c.TenantID, c.TenderID); err != nil {
			return err
		}
		depts, err = x.tenders.WorkingDepartments(ctx, c.TenantID, c.TenderID)
		return err
	})
	if err != nil || t.State.Closed() {
		return portdoc.ExtractionCall{}, err == nil, err
	}
	ent, err := x.entitlements.Get(ctx, c.TenantID)
	if err != nil || !ent.Active() {
		return portdoc.ExtractionCall{}, err == nil, err
	}
	prof, err := x.profiles.Latest(ctx, c.TenantID)
	if err != nil {
		return portdoc.ExtractionCall{}, false, err
	}
	ref, ok := prof.ExtractionSchemaRef()
	if !ok {
		return portdoc.ExtractionCall{}, true, nil
	}
	call := portdoc.ExtractionCall{
		TenantID: c.TenantID, TenderID: c.TenderID, CollectionID: t.CollectionID, SchemaRef: ref, ProfileVersion: prof.Version,
		DocumentIDs: docs, Departments: depts, Plan: ent.Plan, FeatureFlags: ent.FeatureFlags,
		IdempotencyKey: c.TenderID.String() + ":" + c.DueAt.UTC().Format(time.RFC3339Nano),
	}
	if len(docs) > 0 {
		call.TriggerVersion = &docs[0]
	}
	return call, false, nil
}

// counted counts a call that was skipped, retried or ended as terminal on §13.4's extraction calls, and the item
// under the same result in the run.
func (x *Extractions) counted(ctx context.Context, result string) {
	x.metrics.ExtractionCall(result)
	port.ItemResult(ctx, result)
}

// fail backs the request off and, at the bound, records a terminal failure and clears it (§7.2.18 step 11).
func (x *Extractions) fail(ctx context.Context, c portlc.ExtractionClaim, cause error) error {
	err := x.inTenant(ctx, c, func(ctx context.Context) error {
		attempts, err := x.requests.Failed(ctx, c.TenantID, c.TenderID, x.cfg.Policy.Base, x.cfg.Policy.Cap)
		if err != nil || attempts < x.cfg.Policy.MaxTries {
			x.counted(ctx, port.ItemRetry)
			return err
		}
		x.counted(ctx, port.ItemTerminal)
		if err := x.recordTerminal(ctx, c, attempts, codeOf(cause)); err != nil {
			return err
		}
		return x.requests.Clear(ctx, c.TenantID, c.TenderID)
	})
	if err != nil {
		return err
	}
	return cause
}

func (x *Extractions) inTenant(ctx context.Context, c portlc.ExtractionClaim, fn func(context.Context) error) error {
	return x.tx.RunInTenantTx(ctx, c.TenantID, fn)
}
