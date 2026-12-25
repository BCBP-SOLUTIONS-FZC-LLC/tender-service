// Package companyrecords calls the Company Records Service's mesh-only routes (§16.19).
package companyrecords

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

type Client struct {
	peer         *peer.Client
	readTimeout  time.Duration
	writeTimeout time.Duration
}

var (
	_ portcomm.RecordsSource   = (*Client)(nil)
	_ portauth.LibraryPromoter = (*Client)(nil)
	_ portdoc.ClientMatcher    = (*Client)(nil)
)

// WithWriteTimeout sets the timeout of the library creation call (§16.19).
func (c *Client) WithWriteTimeout(d time.Duration) *Client {
	c.writeTimeout = d
	return c
}

// Promote creates the approved answer for a content version, with one retry under the same key (§7.6.9 step 7). A 200
// and a 201 both answer the item. Both the key and the retry make the call safe to repeat.
func (c *Client) Promote(ctx context.Context, tenantID uuid.UUID, key string, call portauth.LibraryPromotionCall) (portauth.LibraryItem, error) {
	var out struct {
		ItemID    uuid.UUID `json:"item_id"`
		VersionID uuid.UUID `json:"version_id"`
		VersionNo int       `json:"version_no"`
	}
	body := map[string]any{
		"kind": "approved_answer", "title": call.Title, "text": call.Text, "owning_department_id": call.OwningDepartmentID,
		"source_content_version_id": call.SourceContentVersionID, "source_tender_id": call.SourceTenderID,
		"requested_by_user_id": call.RequestedByUserID,
	}
	if call.ValidUntil != nil {
		body["valid_until"] = *call.ValidUntil
	}
	if call.ReviewBy != nil {
		body["review_by"] = *call.ReviewBy
	}
	err := c.peer.Do(ctx, peer.Call{
		Operation: "create_library_item", Method: http.MethodPost, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/library/items", Tenant: tenantID,
		Caller: peer.System, Body: body, Timeout: c.writeTimeout, Retries: 1, Response: &out,
		Header: http.Header{"Idempotency-Key": []string{key}}, RetryCode: errcode.IdempotencyKeyInFlight.Name(),
	})
	var se *peer.StatusError
	if errors.As(err, &se) && se.Code != errcode.IdempotencyKeyInFlight.Name() {
		refusal := portauth.ErrLibraryRefused
		if se.Status == http.StatusUnprocessableEntity {
			refusal = portauth.ErrLibraryUnprocessable
		}
		err = fmt.Errorf("%w: %w", refusal, err)
	}
	switch {
	case err == nil:
		return portauth.LibraryItem{ItemID: out.ItemID, VersionID: out.VersionID, VersionNo: out.VersionNo}, nil
	case errors.As(err, &se) && se.Code == errcode.IdempotencyKeyInFlight.Name():
		return portauth.LibraryItem{}, errcode.Wrap(errcode.CompanyRecordsUnavailable, "", err)
	case errors.As(err, &se):
		c.peer.CountUnmapped(se)
		return portauth.LibraryItem{}, errcode.Wrap(errcode.InternalError, "", err)
	case errors.Is(err, peer.ErrUnavailable):
		return portauth.LibraryItem{}, errcode.Wrap(errcode.CompanyRecordsUnavailable, "", err)
	}
	return portauth.LibraryItem{}, errcode.Wrap(errcode.InternalError, "", err)
}

// MatchClients asks which active clients have a contact with the address, within the write timeout and with one retry
// (§16.19).
func (c *Client) MatchClients(ctx context.Context, tenantID uuid.UUID, sender string) ([]uuid.UUID, error) {
	var out struct {
		ClientIDs []uuid.UUID `json:"client_ids"`
	}
	err := c.peer.Do(ctx, peer.Call{
		Operation: "match_client", Method: http.MethodPost, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/clients:match",
		Tenant: tenantID, Caller: peer.System, Body: map[string]any{"address": sender}, Timeout: c.writeTimeout, Retries: 1, Response: &out,
	})
	return out.ClientIDs, err
}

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
		Operation: "list_records", Method: http.MethodGet, Path: path, Tenant: tenantID, Caller: peer.System, Timeout: c.readTimeout, Response: &body,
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
