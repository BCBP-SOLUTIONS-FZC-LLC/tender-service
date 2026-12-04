// Package generation calls the LLM Retrieval and Generation service (LLD §16.10).
package generation

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

type Client struct {
	peer    *peer.Client
	timeout time.Duration
}

var _ portdoc.Extractor = (*Client)(nil)

func New(p *peer.Client, timeout time.Duration) *Client {
	return &Client{peer: p, timeout: timeout}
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
	return refusal(c.peer.Do(ctx, peer.Call{
		Method: http.MethodPost, Path: "/api/v1/extractions/async", Tenant: x.TenantID, Caller: peer.System, Timeout: c.timeout,
		Header: h,
		Body: map[string]any{
			"tender_id": x.TenderID, "schema_ref": x.SchemaRef, "trigger_document_version_id": x.TriggerVersion,
			"document_ids": docs, "scope": map[string]any{"collection_id": x.CollectionID}, "domain": "tender",
			"profile_version": x.ProfileVersion, "recipients": recipients,
		},
	}))
}

// refusal gives a refused call its Tender answer (§16.10). An outage or a quota answer stays uncoded, so the
// job repeats the call.
func refusal(err error) error {
	var se *peer.StatusError
	if !errors.As(err, &se) || se.Status == http.StatusTooManyRequests {
		return err
	}
	switch se.Code {
	case "TENDER_CLOSED":
		return errcode.Wrap(errcode.TenderClosed, "", err)
	case "TENANT_NOT_ACTIVE":
		return errcode.Wrap(errcode.TenantNotActive, "", err)
	}
	return errcode.Wrap(errcode.InternalError, "", err)
}
