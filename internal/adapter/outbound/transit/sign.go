package transit

import (
	"context"
	"crypto"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.SigningKeys = (*Client)(nil)

// Sign sends the SHA-256 digest to the tenant's sealing key and returns the ASN.1 signature and its key version
// (§16.16).
func (c *Client) Sign(ctx context.Context, tenantID uuid.UUID, keyVersion int, digest []byte) ([]byte, int, error) {
	var resp struct {
		Data struct {
			Signature  string `json:"signature"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	body := map[string]any{"input": base64.StdEncoding.EncodeToString(digest), "prehashed": true, "hash_algorithm": "sha2-256"}
	if keyVersion > 0 {
		body["key_version"] = keyVersion
	}
	err := c.sealing(ctx, http.MethodPost, "sign", tenantID, body, &resp)
	if err != nil {
		return nil, 0, err
	}
	var version int
	encoded, ok := "", false
	if rest, found := strings.CutPrefix(resp.Data.Signature, "vault:v"); found {
		var v string
		v, encoded, ok = strings.Cut(rest, ":")
		version, _ = strconv.Atoi(v)
	}
	sig, decodeErr := base64.StdEncoding.DecodeString(encoded)
	if !ok || version == 0 || decodeErr != nil {
		return nil, 0, sealingUnavailable(errors.New("transit sign answered no versioned signature"))
	}
	return sig, version, nil
}

// LatestVersion reads the current version of the tenant's sealing key.
func (c *Client) LatestVersion(ctx context.Context, tenantID uuid.UUID) (int, error) {
	var resp struct {
		Data struct {
			LatestVersion int `json:"latest_version"`
		} `json:"data"`
	}
	if err := c.sealing(ctx, http.MethodGet, "keys", tenantID, nil, &resp); err != nil {
		return 0, err
	}
	if resp.Data.LatestVersion == 0 {
		return 0, sealingUnavailable(errors.New("transit names no current sealing key version"))
	}
	return resp.Data.LatestVersion, nil
}

// PublicKey reads the public key of a sealing key version (§7.4.1 step 10).
func (c *Client) PublicKey(ctx context.Context, tenantID uuid.UUID, keyVersion int) (crypto.PublicKey, error) {
	var resp struct {
		Data struct {
			Keys map[string]struct {
				PublicKey string `json:"public_key"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := c.sealing(ctx, http.MethodGet, "keys", tenantID, nil, &resp); err != nil {
		return nil, err
	}
	block, _ := pem.Decode([]byte(resp.Data.Keys[strconv.Itoa(keyVersion)].PublicKey))
	if block == nil {
		return nil, sealingUnavailable(fmt.Errorf("transit holds no public key for version %d", keyVersion))
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, sealingUnavailable(err)
	}
	return pub, nil
}

// Chain reads the sealing certificate chain of a key version from the KV path, leaf first, and keeps it for the life of
// the process, since a key version's certificate never changes.
func (c *Client) Chain(ctx context.Context, tenantID uuid.UUID, keyVersion int) ([]*x509.Certificate, error) {
	cacheKey := tenantID.String() + "/" + strconv.Itoa(keyVersion)
	c.mu.Lock()
	chain, ok := c.chains[cacheKey]
	c.mu.Unlock()
	if ok {
		return chain, nil
	}
	token, err := c.currentToken(ctx)
	if err != nil {
		return nil, sealingUnavailable(err)
	}
	var resp struct {
		Data struct {
			Data map[string]string `json:"data"`
		} `json:"data"`
	}
	err = c.peer.Do(ctx, peer.Call{
		Method: http.MethodGet, Path: "/v1/" + strings.ReplaceAll(c.cfg.ChainPathTemplate, "{tenant_id}", tenantID.String()),
		Caller: peer.Workload, Header: http.Header{"X-Vault-Token": {token}}, Timeout: c.cfg.Timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		return nil, sealingUnavailable(err)
	}
	rest := []byte(resp.Data.Data[strconv.Itoa(keyVersion)])
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, sealingUnavailable(err)
		}
		chain = append(chain, cert)
	}
	if len(chain) == 0 {
		return nil, sealingUnavailable(fmt.Errorf("no sealing certificate chain for key version %d", keyVersion))
	}
	c.mu.Lock()
	if c.chains == nil {
		c.chains = map[string][]*x509.Certificate{}
	}
	c.chains[cacheKey] = chain
	c.mu.Unlock()
	return chain, nil
}

func (c *Client) sealing(ctx context.Context, method, op string, tenantID uuid.UUID, body, response any) error {
	token, err := c.currentToken(ctx)
	if err != nil {
		return sealingUnavailable(err)
	}
	key := strings.ReplaceAll(c.cfg.SealingKeyTemplate, "{tenant_id}", tenantID.String())
	err = c.peer.Do(ctx, peer.Call{
		Method: method, Path: fmt.Sprintf("/v1/%s/%s/%s", c.cfg.Mount, op, key), Caller: peer.Workload,
		Header: http.Header{"X-Vault-Token": {token}}, Body: body, Timeout: c.cfg.Timeout, Retries: 1, Response: response,
	})
	if err != nil {
		return sealingUnavailable(err)
	}
	return nil
}

func sealingUnavailable(err error) error {
	return errcode.Wrap(errcode.SealingUnavailable, "", err)
}
