// Package companyrecords calls the Company Records Service's mesh-only routes (§16.19).
package companyrecords

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

type Client struct {
	peer        *peer.Client
	readTimeout time.Duration
}

var _ portcomm.RecordsSource = (*Client)(nil)

func New(p *peer.Client, readTimeout time.Duration) *Client {
	return &Client{peer: p, readTimeout: readTimeout}
}

// RecordsPage reads one page of the tenant's records. The resynchronisation job retries a failed page with backoff, so
// the call makes no retry of its own.
func (c *Client) RecordsPage(ctx context.Context, tenantID uuid.UUID, cursor string) (portcomm.RecordsPage, error) {
	path := "/api/v1/internal/tenants/" + tenantID.String() + "/records"
	if cursor != "" {
		path += "?cursor=" + url.QueryEscape(cursor)
	}
	var body struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor *string           `json:"next_cursor"`
	}
	if err := c.peer.Do(ctx, peer.Call{
		Method: http.MethodGet, Path: path, Tenant: tenantID, Caller: peer.System, Timeout: c.readTimeout, Response: &body,
	}); err != nil {
		return portcomm.RecordsPage{}, err
	}
	page := portcomm.RecordsPage{Records: make([]commercial.CopyRecord, 0, len(body.Items))}
	if body.NextCursor != nil {
		page.NextCursor = *body.NextCursor
	}
	for _, raw := range body.Items {
		var item struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return portcomm.RecordsPage{}, err
		}
		_, r, err := commercial.ParseCopyRecord(item.Type, raw)
		if err != nil {
			return portcomm.RecordsPage{}, err
		}
		page.Records = append(page.Records, r)
	}
	return page, nil
}
