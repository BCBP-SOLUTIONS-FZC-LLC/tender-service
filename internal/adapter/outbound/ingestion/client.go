// Package ingestion is the client of the Ingestion service's re-index route (LLD §16.11).
package ingestion

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

type Client struct {
	peer    *peer.Client
	timeout time.Duration
}

func New(p *peer.Client, timeout time.Duration) *Client { return &Client{peer: p, timeout: timeout} }

// Reindex asks for a quarantined version to be processed again. It is not retried (§16.11).
func (c *Client) Reindex(ctx context.Context, tenantID, versionID uuid.UUID) error {
	err := c.peer.Do(ctx, peer.Call{
		Operation: "reindex", Method: http.MethodPost, Path: "/internal/reindex/" + versionID.String(), Tenant: tenantID, Caller: peer.System, Timeout: c.timeout,
	})
	var se *peer.StatusError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &se) && se.Status == http.StatusConflict:
		return errcode.Wrap(errcode.IngestionRefused, "", err)
	case errors.As(err, &se):
		return c.peer.Unmapped(se)
	}
	return errcode.Wrap(errcode.IngestionUnavailable, "", err)
}
