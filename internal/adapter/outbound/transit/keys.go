package transit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.ErasureKeys = (*Client)(nil)

// KeyName is the name of the tenant's erasure key (§16.16).
func (c *Client) KeyName(tenantID uuid.UUID) string {
	return strings.ReplaceAll(c.cfg.ErasureKeyTemplate, "{tenant_id}", tenantID.String())
}

// keyCall is a call on the key itself, `/v1/<mount>/keys/<key><suffix>`, as opposed to an operation under it.
func (c *Client) keyCall(ctx context.Context, method, suffix string, tenantID uuid.UUID, body, response any) error {
	token, err := c.currentToken(ctx)
	if err != nil {
		return unavailable(err)
	}
	path := fmt.Sprintf("/v1/%s/keys/%s%s", c.cfg.Mount, url.PathEscape(c.KeyName(tenantID)), suffix)
	err = c.peer.Do(ctx, peer.Call{
		Method: method, Path: path, Caller: peer.Workload, Header: http.Header{"X-Vault-Token": {token}},
		Body: body, Timeout: c.cfg.Timeout, Retries: 1, Response: response, KeepErrorBody: true,
	})
	var se *peer.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return errKeyAbsent
	}
	if err != nil {
		return unavailable(err)
	}
	return nil
}

var errKeyAbsent = errors.New("the erasure key is absent")

// Exists reports whether the tenant's erasure key is present.
func (c *Client) Exists(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	var out map[string]any
	err := c.keyCall(ctx, http.MethodGet, "", tenantID, nil, &out)
	if errors.Is(err, errKeyAbsent) {
		return false, nil
	}
	return err == nil, err
}

// Delete enables deletion on the key and deletes it, then reads the key again to confirm. An absent key counts as deleted,
// so a repeat after a crash between the two calls, or by the reconciler, finishes (§19.6 destruction step 4, §20.4 rule 6).
func (c *Client) Delete(ctx context.Context, tenantID uuid.UUID) error {
	present, err := c.Exists(ctx, tenantID)
	if err != nil || !present {
		return err
	}
	if err := c.keyCall(ctx, http.MethodPost, "/config", tenantID, map[string]any{"deletion_allowed": true}, nil); err != nil && !errors.Is(err, errKeyAbsent) {
		return err
	}
	if err := c.keyCall(ctx, http.MethodDelete, "", tenantID, nil, nil); err != nil && !errors.Is(err, errKeyAbsent) {
		return err
	}
	still, err := c.Exists(ctx, tenantID)
	if err != nil {
		return err
	}
	if still {
		return unavailable(errors.New("the transit engine still holds the erasure key after its deletion"))
	}
	return nil
}
