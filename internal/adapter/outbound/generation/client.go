// Package generation calls the LLM Retrieval and Generation service (LLD §16.10).
package generation

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

type Client struct {
	peer          *peer.Client
	timeout, read time.Duration
}

var (
	_ portdoc.Extractor        = (*Client)(nil)
	_ portdoc.ExtractionReader = (*Client)(nil)
)

// New takes the start and the read timeouts of §16.10.
func New(p *peer.Client, timeout, read time.Duration) *Client {
	return &Client{peer: p, timeout: timeout, read: read}
}

type recipient struct {
	Kind string    `json:"kind"`
	ID   uuid.UUID `json:"id"`
}

// StartExtraction makes one call; the extraction job repeats a failed one with backoff.
func (c *Client) StartExtraction(ctx context.Context, x portdoc.ExtractionCall) error {
	recipients := make([]recipient, len(x.Departments))
	for i, d := range x.Departments {
		recipients[i] = recipient{Kind: "department", ID: d}
	}
	docs := x.DocumentIDs
	if docs == nil {
		docs = []uuid.UUID{}
	}
	h := http.Header{}
	h.Set("Idempotency-Key", x.IdempotencyKey)
	h.Set("x-plan", x.Plan)
	h.Set("x-feature-flags", strings.Join(x.FeatureFlags, ","))
	return c.refusal(c.peer.Do(ctx, peer.Call{
		Method: http.MethodPost, Path: "/api/v1/extractions/async", Tenant: x.TenantID, Caller: peer.System, Timeout: c.timeout,
		Header: h,
		Body: map[string]any{
			"tender_id": x.TenderID, "schema_ref": x.SchemaRef, "trigger_document_version_id": x.TriggerVersion,
			"document_ids": docs, "scope": map[string]any{"collection_id": x.CollectionID}, "domain": "tender",
			"profile_version": x.ProfileVersion, "recipients": recipients,
		},
	}))
}

// knownCodes are the answers of the generation service that §16.10 names.
var knownCodes = map[string]bool{
	"QUOTA_EXHAUSTED": true, "TENDER_CLOSED": true, "TENANT_NOT_ACTIVE": true, "WORKFLOW_STATE_CONFLICT": true,
	"IDEMPOTENCY_KEY_CONFLICT": true, "PROFILE_VERSION_NOT_FOUND": true, "ARTEFACT_NOT_FOUND": true,
	"COLLECTION_NOT_FOUND": true, "GENERATION_NOT_FOUND": true, "PACK_INVALID": true, "USER_INPUT_OVER_BUDGET": true,
	"PACK_UNAVAILABLE": true, "PLAN_NOT_RECOGNISED": true,
}

// refusal gives a refused call its Tender answer (§16.10). An outage or a quota answer stays uncoded, so the
// job repeats the call.
func (c *Client) refusal(err error) error {
	var se *peer.StatusError
	if !errors.As(err, &se) || se.Status == http.StatusTooManyRequests {
		return err
	}
	switch {
	case se.Code == "TENDER_CLOSED":
		return errcode.Wrap(errcode.TenderClosed, "", err)
	case se.Code == "TENANT_NOT_ACTIVE":
		return errcode.Wrap(errcode.TenantNotActive, "", err)
	case knownCodes[se.Code]:
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return c.peer.Unmapped(se)
}

// extractionField is one field of an extraction result as the generation subsystem returns it.
type extractionField struct {
	Outcome         string              `json:"outcome"`
	GapReason       string              `json:"gap_reason"`
	Extracts        []documents.Extract `json:"extracts"`
	Interpretation  map[string]any      `json:"interpretation"`
	ChosenExtractID *string             `json:"chosen_extract_id"`
}

// ReadExtraction reads a finished extraction in one call. The route and body are the working assumption
// of TS-Q34: the artefact version's fields, keyed by field key, as R-4 answers them.
func (c *Client) ReadExtraction(ctx context.Context, tenantID uuid.UUID, artefactID, artefactVersionID string) (documents.KeyInformation, error) {
	var body struct {
		EvidenceTier string                     `json:"evidence_tier"`
		Fields       map[string]extractionField `json:"fields"`
	}
	err := c.peer.Do(ctx, peer.Call{
		Method: http.MethodGet, Path: "/api/v1/artefacts/" + url.PathEscape(artefactID) + "/versions/" + url.PathEscape(artefactVersionID),
		Tenant: tenantID, Caller: peer.System, Timeout: c.read, Retries: 1, Response: &body,
	})
	if err != nil {
		return documents.KeyInformation{}, c.refusal(err)
	}
	keys := make([]string, 0, len(body.Fields))
	for k := range body.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := documents.KeyInformation{EvidenceGrade: body.EvidenceTier, Fields: make([]documents.KeyField, 0, len(keys))}
	for _, k := range keys {
		f := body.Fields[k]
		outcome := documents.OutcomeFound
		switch {
		case f.Outcome != "":
			outcome = f.Outcome
		case f.GapReason == documents.OutcomeNotApplicable:
			outcome = documents.OutcomeNotApplicable
		case f.GapReason != "":
			outcome = documents.OutcomeNoSupport
		}
		extracts := f.Extracts
		if extracts == nil {
			extracts = []documents.Extract{}
		}
		out.Fields = append(out.Fields, documents.KeyField{
			Key: k, Outcome: outcome, Extracts: extracts, Interpretation: f.Interpretation, ChosenExtractID: f.ChosenExtractID,
			Provenance: documents.ProvenanceDocument, Verification: documents.Unverified,
		})
	}
	return out, nil
}
