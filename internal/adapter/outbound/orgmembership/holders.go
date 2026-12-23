package orgmembership

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
)

// holderPages bounds the pages of one members-by-role read.
const holderPages = 20

var errHolderPages = errors.New("orgmembership: the members-by-role read did not end within its page bound")

// Holders reads every page of the active members of the tenant who hold the role (LLD §16.4). The answer is taken as
// pages of items[].user_id with next_cursor, the shape open item B25 has yet to confirm. Any failure is an error, and
// the caller then adds no holder (§16.4 rule 3, §6.2.4.1).
func (d *Departments) Holders(ctx context.Context, tenantID, roleID uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	cursor := ""
	for range holderPages {
		q := url.Values{"role_id": {roleID.String()}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var resp struct {
			Items []struct {
				UserID uuid.UUID `json:"user_id"`
			} `json:"items"`
			NextCursor *string `json:"next_cursor"`
		}
		err := d.peer.Do(ctx, peer.Call{
			Operation: "tenant_members", Method: http.MethodGet, Path: "/api/v1/internal/tenants/" + tenantID.String() + "/members?" + q.Encode(), Tenant: tenantID,
			Caller: peer.System, Timeout: d.timeout, Retries: 1, Response: &resp,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range resp.Items {
			out = append(out, it.UserID)
		}
		if resp.NextCursor == nil || *resp.NextCursor == "" {
			return out, nil
		}
		cursor = *resp.NextCursor
	}
	return nil, errHolderPages
}
