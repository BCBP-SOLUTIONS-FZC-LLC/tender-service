package generation

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

var _ portauth.Generation = (*Client)(nil)

var levelNames = map[identity.Level]string{
	identity.LevelPreparator: "preparator", identity.LevelReviewer: "reviewer", identity.LevelApprover: "approver",
}

// headers are a generation call's identity headers: the acting person's, the starter's stored on a run, or the
// automation principal's (§16.10 rule 2). The call itself is a workload call, which sets none.
func headers(tenantID uuid.UUID, who portauth.Caller, key string) http.Header {
	h := http.Header{}
	h.Set("x-user-id", who.UserID.String())
	h.Set("x-tenant-id", tenantID.String())
	h.Set("x-tenant-roles", strings.Join(who.Roles, ","))
	parts := make([]string, 0, len(who.Departments))
	for d, lvl := range who.Departments {
		parts = append(parts, d.String()+":"+levelNames[lvl])
	}
	h.Set("x-departments", strings.Join(parts, ","))
	h.Set("x-plan", who.Plan)
	h.Set("x-feature-flags", strings.Join(who.FeatureFlags, ","))
	h.Set("x-residency-mode", who.Residency)
	if key != "" {
		h.Set("Idempotency-Key", key)
	}
	return h
}

func recipients(rs []portauth.Recipient) []portauth.Recipient {
	if rs == nil {
		return []portauth.Recipient{}
	}
	return rs
}

// Draft opens the Assistance draft stream, or a regeneration's (§7.3.16 step 5).
func (c *Client) Draft(ctx context.Context, tenantID uuid.UUID, who portauth.Caller, call portauth.DraftCall) (io.ReadCloser, error) {
	p := peer.Call{Operation: "stream_generation", Method: http.MethodPost, Tenant: tenantID, Caller: peer.Workload, Timeout: c.timeout, Header: headers(tenantID, who, call.Key)}
	if r := call.Regenerate; r != nil {
		p.Path = "/api/v1/artefacts/" + url.PathEscape(r.ArtefactID) + "/sections/" + url.PathEscape(call.SectionRef) + "/regenerate"
		p.Body = map[string]any{
			"base_version_id": r.BaseVersionID, "instruction": optional(call.Prompt), "recipients": recipients(call.Recipients),
			"review_context": r.ReviewContext,
		}
	} else {
		p.Path = "/api/v1/sections/drafts"
		p.Body = map[string]any{
			"tender_id": call.TenderID, "tender_section_ref": call.SectionRef, "section_type": call.SectionType,
			"user_prompt": call.Prompt, "requested_mode": "assistance", "scope": map[string]any{"tender_id": call.TenderID},
			"domain": "tender", "profile_version": call.ProfileVersion, "regime": call.Regime, "structure": call.Structure,
			"recipients": recipients(call.Recipients),
		}
	}
	notFound := errcode.LlmUnavailable
	if call.Regenerate != nil {
		notFound = errcode.GenerationNotFound
	}
	body, err := c.peer.Stream(ctx, p)
	var down *peer.UnavailableError
	if errors.As(err, &down) && down.Code == "PACK_UNAVAILABLE" {
		return body, errcode.Wrap(errcode.ProfileUnresolvable, "", err)
	}
	return body, c.generationError(err, notFound)
}

func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// StartRun starts an Automation run with the run id as its key (§7.3.17 step 7).
func (c *Client) StartRun(ctx context.Context, tenantID uuid.UUID, who portauth.Caller, call portauth.RunCall) (portauth.RunStarted, error) {
	var out struct {
		GenerationID string `json:"generation_id"`
		ArtefactID   string `json:"artefact_id"`
	}
	err := c.peer.Do(ctx, peer.Call{
		Operation: "start_generation", Method: http.MethodPost, Path: "/api/v1/generations", Tenant: tenantID, Caller: peer.Workload, Timeout: c.timeout, Retries: 1,
		Header: headers(tenantID, who, call.RunID.String()), Response: &out,
		Body: map[string]any{
			"capability": call.Capability, "tender_id": call.TenderID, "target_ref": call.DeliverableID.String(),
			"requested_mode": "automation", "outline_gate": true, "scope": map[string]any{"tender_id": call.TenderID},
			"recipients": recipients(call.Recipients), "domain": "tender", "profile_version": call.ProfileVersion,
			"regime": call.Regime, "structure": call.Structure,
		},
	})
	return portauth.RunStarted{GenerationID: out.GenerationID, ArtefactID: out.ArtefactID}, c.generationError(err, errcode.LlmUnavailable)
}

// Run reads a run's state (§16.10, GET /generations/{id}).
func (c *Client) Run(ctx context.Context, tenantID uuid.UUID, generationID string) (portauth.RunState, error) {
	var out struct {
		GenerationID  string  `json:"generation_id"`
		ArtefactID    string  `json:"artefact_id"`
		Status        string  `json:"status"`
		CurrentStage  *string `json:"current_stage"`
		FailureReason *string `json:"failure_reason"`
		Outline       struct {
			State    string                  `json:"state"`
			Version  *int                    `json:"version"`
			Sections []portauth.OutlineEntry `json:"sections"`
		} `json:"outline"`
		Progress struct {
			Complete int `json:"complete"`
			Total    int `json:"total"`
		} `json:"progress"`
	}
	err := c.peer.Do(ctx, peer.Call{
		Operation: "read_generation", Method: http.MethodGet, Path: "/api/v1/generations/" + url.PathEscape(generationID), Tenant: tenantID, Caller: peer.System,
		Timeout: c.read, Retries: 1, Response: &out,
	})
	if err != nil {
		return portauth.RunState{}, runError(err, c.generationError(err, errcode.GenerationNotFound))
	}
	return portauth.RunState{
		GenerationID: out.GenerationID, ArtefactID: out.ArtefactID, Status: out.Status, OutlineState: out.Outline.State,
		OutlineVersion: out.Outline.Version, OutlineSections: out.Outline.Sections, Stage: out.CurrentStage,
		SectionsComplete: out.Progress.Complete, SectionsTotal: out.Progress.Total, Reason: out.FailureReason,
	}, nil
}

// ApproveOutline approves the outline version the caller saw (§7.3.18 step 3). A stale version answers
// OUTLINE_VERSION_STALE and a gate that is not open OUTLINE_NOT_READY. Any other 409 is mapped as §16.10 states
// or answers 500 and is counted.
func (c *Client) ApproveOutline(ctx context.Context, tenantID uuid.UUID, who portauth.Caller, generationID string, version int, key string) error {
	err := c.peer.Do(ctx, peer.Call{
		Operation: "approve_outline", Method: http.MethodPost, Path: "/api/v1/generations/" + url.PathEscape(generationID) + "/outline/approve", Tenant: tenantID,
		Caller: peer.Workload, Timeout: c.timeout, Retries: 1, Header: headers(tenantID, who, key), Body: map[string]any{"outline_version": version},
	})
	var se *peer.StatusError
	if errors.As(err, &se) && se.Status == http.StatusConflict {
		switch se.Code {
		case "WORKFLOW_STATE_CONFLICT":
			return errcode.Wrap(errcode.OutlineVersionStale, "", err)
		case "GATE_NOT_OPEN":
			return errcode.Wrap(errcode.OutlineNotReady, "", err)
		case "TENDER_CLOSED", "IDEMPOTENCY_KEY_CONFLICT":
		default:
			return c.peer.Unmapped(se)
		}
	}
	return c.generationError(err, errcode.LlmUnavailable)
}

// CancelRun asks the generation subsystem to cancel a run (§7.3.19 step 3).
func (c *Client) CancelRun(ctx context.Context, tenantID uuid.UUID, who portauth.Caller, generationID, key string) error {
	err := c.peer.Do(ctx, peer.Call{
		Operation: "cancel_generation", Method: http.MethodPost, Path: "/api/v1/generations/" + url.PathEscape(generationID) + "/cancel", Tenant: tenantID,
		Caller: peer.Workload, Timeout: c.timeout, Retries: 1, Header: headers(tenantID, who, key), Body: map[string]any{},
	})
	mapped := c.generationError(err, errcode.LlmUnavailable)
	var se *peer.StatusError
	if errors.As(err, &se) && se.Status == http.StatusConflict && se.Code == "WORKFLOW_STATE_CONFLICT" {
		return errors.Join(portauth.ErrRunEnded, mapped) // the run is in no state a cancel is valid for
	}
	return runError(err, mapped)
}

// runError marks the subsystem's coded 404 on a run route as ErrRunUnknown. A bare 404, a proxy's, is not one.
// The subsystem names a run it does not have ARTEFACT_NOT_FOUND as well.
func runError(err, mapped error) error {
	var se *peer.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound && (se.Code == "GENERATION_NOT_FOUND" || se.Code == "ARTEFACT_NOT_FOUND") {
		return errors.Join(portauth.ErrRunUnknown, mapped)
	}
	return mapped
}

// SectionVersion reads a generated Section version's text and its version's groundedness for the Section: the
// unsupported claims and the cited document versions (§7.3.6 steps 6 and 7).
func (c *Client) SectionVersion(ctx context.Context, tenantID uuid.UUID, artefactID, sectionRef, versionNo string) (portauth.SectionVersion, error) {
	var content struct {
		Content string `json:"content"`
	}
	base := "/api/v1/artefacts/" + url.PathEscape(artefactID)
	err := c.peer.Do(ctx, peer.Call{
		Operation: "read_section_version", Method: http.MethodGet, Path: base + "/sections/" + url.PathEscape(sectionRef) + "/versions/" + url.PathEscape(versionNo) + "/content",
		Tenant: tenantID, Caller: peer.System, Timeout: c.read, Retries: 1, Response: &content,
	})
	if err != nil {
		return portauth.SectionVersion{}, c.generationError(err, errcode.GenerationVersionNotFound)
	}
	var version struct {
		Sections []struct {
			SectionRef   *string `json:"section_ref"`
			Groundedness *struct {
				Unsupported int `json:"unsupported"`
				Cited       []struct {
					DocumentVersion string `json:"document_version"`
				} `json:"cited_document_versions"`
			} `json:"groundedness"`
		} `json:"sections"`
	}
	err = c.peer.Do(ctx, peer.Call{
		Operation: "read_artefact_version", Method: http.MethodGet, Path: base + "/versions/" + url.PathEscape(versionNo), Tenant: tenantID, Caller: peer.System,
		Timeout: c.read, Retries: 1, Response: &version,
	})
	if err != nil {
		return portauth.SectionVersion{}, c.generationError(err, errcode.GenerationVersionNotFound)
	}
	out := portauth.SectionVersion{Text: content.Content}
	for _, s := range version.Sections {
		if s.SectionRef == nil || *s.SectionRef != sectionRef || s.Groundedness == nil {
			continue
		}
		out.Unsupported = s.Groundedness.Unsupported
		for _, c := range s.Groundedness.Cited {
			if id, err := uuid.Parse(c.DocumentVersion); err == nil {
				out.Cited = append(out.Cited, id)
			}
		}
	}
	return out, nil
}

// generationError maps a refused call to its Tender answer (§16.10); notFound is the answer for a missing artefact.
// A 401 answers 500 INTERNAL_ERROR (§16.1.5 rule 5). §16.10 answers any other failure 503 LLM_UNAVAILABLE, and a
// refusal with a code the table does not name is counted before it does.
func (c *Client) generationError(err error, notFound errcode.Code) error {
	if err == nil {
		return nil
	}
	var se *peer.StatusError
	if !errors.As(err, &se) {
		return errcode.Wrap(errcode.LlmUnavailable, "", err)
	}
	if se.Status == http.StatusUnauthorized {
		return c.peer.Unmapped(se)
	}
	if !knownCodes[se.Code] && se.Status != http.StatusTooManyRequests {
		c.peer.CountUnmapped(se)
	}
	if definitive(se) {
		err = errors.Join(portauth.ErrRefused, err)
	}
	switch se.Code {
	case "QUOTA_EXHAUSTED":
		return errcode.Wrap(errcode.GenerationQuotaExhausted, "", err).WithRetryAfter(se.RetryAfter)
	case "TENDER_CLOSED":
		return errcode.Wrap(errcode.TenderClosed, "", err)
	case "TENANT_NOT_ACTIVE":
		return errcode.Wrap(errcode.TenantNotActive, "", err)
	case "PACK_INVALID":
		return errcode.Wrap(errcode.GenerationProfileInvalid, "", err)
	case "PACK_UNAVAILABLE":
		return errcode.Wrap(errcode.ProfileUnresolvable, "", err)
	case "USER_INPUT_OVER_BUDGET":
		return errcode.Wrap(errcode.UserInputOverBudget, "", err)
	case "PROFILE_VERSION_NOT_FOUND":
		return errcode.Wrap(errcode.ProfileVersionNotFound, "", err)
	case "ARTEFACT_NOT_FOUND", "COLLECTION_NOT_FOUND", "GENERATION_NOT_FOUND":
		if notFound != errcode.LlmUnavailable {
			return errcode.Wrap(notFound, "", err)
		}
	case "IDEMPOTENCY_KEY_CONFLICT", "PLAN_NOT_RECOGNISED", "GATE_NOT_OPEN":
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return errcode.Wrap(errcode.LlmUnavailable, "", err)
}

// definitive is a refusal that ends a run's start as start_failed: 403, 409, 413, 422, 429 and
// 404 PROFILE_VERSION_NOT_FOUND (§7.3.17 step 9).
func definitive(se *peer.StatusError) bool {
	switch se.Status {
	case http.StatusForbidden, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return true
	}
	return se.Status == http.StatusNotFound && se.Code == "PROFILE_VERSION_NOT_FOUND"
}
