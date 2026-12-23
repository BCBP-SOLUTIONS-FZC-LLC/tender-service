// Package auditlog reads a tenant's entries of Tender event types from the Audit Log (LLD §16.8 AL-7).
package auditlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.AuditLog = (*Client)(nil)

// pageSize keeps a page under the 4 MiB the peer client reads: an entry's metadata is cut at 8 KB.
const pageSize = 200

// Client reads the Audit Log's tenant entry route as the system caller, with one retry, under the peer's timeout.
type Client struct {
	peer    *peer.Client
	timeout time.Duration
}

func New(p *peer.Client, timeout time.Duration) *Client {
	return &Client{peer: p, timeout: timeout}
}

type answer struct {
	Events []struct {
		ID         string          `json:"id"`
		OccurredAt time.Time       `json:"occurred_at"`
		EntryType  string          `json:"entry_type"`
		Metadata   json.RawMessage `json:"metadata"`
	} `json:"events"`
	NextCursor *string `json:"next_cursor"`
}

// TenantEntries follows the cursor to the end. The peer answers newest first, so the list is turned round.
func (c *Client) TenantEntries(ctx context.Context, tenantID uuid.UUID, from time.Time, entryTypes []string) ([]portlc.AuditEntry, error) {
	var out []portlc.AuditEntry
	var cursor string
	var used []string
	for {
		q := url.Values{"tenant_id": {tenantID.String()}, "from": {from.UTC().Format(time.RFC3339Nano)}, "limit": {strconv.Itoa(pageSize)}}
		q["entry_type"] = entryTypes
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var got answer
		err := c.peer.Do(ctx, peer.Call{
			Operation: "audit_events", Method: http.MethodGet, Path: "/api/v1/internal/audit/events?" + q.Encode(), Tenant: tenantID, Caller: peer.System,
			Timeout: c.timeout, Retries: 1, Response: &got,
		})
		if err != nil {
			return nil, fmt.Errorf("audit log read: %w", err)
		}
		for _, e := range got.Events {
			out = append(out, portlc.AuditEntry{ID: e.ID, OccurredAt: e.OccurredAt, EntryType: e.EntryType, Metadata: e.Metadata})
		}
		if got.NextCursor == nil || *got.NextCursor == "" {
			break
		}
		if slices.Contains(used, *got.NextCursor) {
			return nil, errors.New("audit log read: the cursor repeats")
		}
		cursor = *got.NextCursor
		used = append(used, cursor)
	}
	slices.Reverse(out)
	return out, nil
}
