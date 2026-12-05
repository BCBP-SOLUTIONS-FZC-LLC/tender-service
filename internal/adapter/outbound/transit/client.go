package transit

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const serviceAccountToken = "/var/run/secrets/kubernetes.io/serviceaccount/token"

type Config struct {
	Mount              string
	ErasureKeyTemplate string
	SealingKeyTemplate string
	// ChainPathTemplate is the KV path of a tenant's sealing certificate chains, one PEM chain per key version.
	ChainPathTemplate string
	AuthRole          string
	// TokenFile holds a static token for the local dev server; empty means Kubernetes auth.
	TokenFile string
	Timeout   time.Duration
}

type Client struct {
	peer    *peer.Client
	cfg     Config
	now     func() time.Time
	login   func(ctx context.Context) (string, time.Duration, error)
	metrics port.Metrics

	mu      sync.Mutex
	token   string
	renewAt time.Time
	chains  map[string][]*x509.Certificate
}

func New(p *peer.Client, cfg Config) *Client {
	c := &Client{peer: p, cfg: cfg, now: time.Now, metrics: port.NopMetrics{}}
	c.login = c.kubernetesLogin
	if cfg.TokenFile != "" {
		c.login = c.fileToken
	}
	return c
}

// WithMetrics sets where a failed decrypt is counted by reason (§13.4).
func (c *Client) WithMetrics(m port.Metrics) *Client {
	c.metrics = m
	return c
}

// Reasons of a failed decrypt, the values of decrypt_failures_total (§13.4).
const (
	reasonUnavailable     = "engine_unavailable"
	reasonKeyMissing      = "key_missing"
	reasonContextMismatch = "context_mismatch"
)

// decryptReason classifies a failed decrypt for decrypt_failures_total. The transit engine answers a refusal 400 with
// error text and no code, so the text decides: "encryption key not found" is a key that is gone, and a token that fails
// authentication, or a request with no usable context, is not opened under the tenant, table and row it was sealed for.
// Any other failure is the engine being unavailable.
func decryptReason(err error) string {
	var se *peer.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadRequest {
		return reasonUnavailable
	}
	return reasonOfText(engineErrors(se.Body))
}

// reasonOfText classifies the error text of a refused decrypt, from a 400 body or from an item of a batch answer.
func reasonOfText(text string) string {
	switch {
	case strings.Contains(text, "encryption key not found"):
		return reasonKeyMissing
	case strings.Contains(text, "message authentication failed"), strings.Contains(text, "'context' for key derivation"),
		strings.Contains(text, "base64-decode context"):
		return reasonContextMismatch
	}
	return reasonUnavailable
}

// engineErrors joins the errors array of the engine's refusal body.
func engineErrors(body []byte) string {
	var b struct {
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(body, &b)
	return strings.Join(b.Errors, "; ")
}

// failed counts a failed decrypt and gives its answer, 503 ENCRYPTION_UNAVAILABLE whatever the reason (§16.16 rule 5).
func (c *Client) failed(reason string, err error) error {
	c.metrics.DecryptFailure(reason)
	return unavailable(err)
}

func (c *Client) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plaintext []byte) (string, error) {
	var resp struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	err := c.call(ctx, "encrypt", tenantID, map[string]string{
		"plaintext": base64.StdEncoding.EncodeToString(plaintext),
		"context":   derivation(tenantID, table, rowID),
	}, &resp)
	if err != nil {
		return "", err
	}
	return resp.Data.Ciphertext, nil
}

func (c *Client) Decrypt(ctx context.Context, tenantID uuid.UUID, items []port.Protected) ([][]byte, error) {
	if len(items) == 0 {
		return nil, nil
	}
	type input struct {
		Ciphertext string `json:"ciphertext"`
		Context    string `json:"context"`
	}
	batch := make([]input, len(items))
	for i, it := range items {
		batch[i] = input{Ciphertext: it.Ciphertext, Context: derivation(tenantID, it.Table, it.RowID)}
	}
	var resp struct {
		Data struct {
			BatchResults []struct {
				Plaintext string `json:"plaintext"`
				Error     string `json:"error"`
			} `json:"batch_results"`
		} `json:"data"`
	}
	if err := c.call(ctx, "decrypt", tenantID, map[string]any{"batch_input": batch}, &resp); err != nil {
		c.metrics.DecryptFailure(decryptReason(err))
		return nil, err
	}
	if len(resp.Data.BatchResults) != len(items) {
		return nil, c.failed(reasonUnavailable, fmt.Errorf("transit decrypt answered %d of %d", len(resp.Data.BatchResults), len(items)))
	}
	out := make([][]byte, len(items))
	for i, r := range resp.Data.BatchResults {
		if r.Error != "" {
			return nil, c.failed(reasonOfText(r.Error), fmt.Errorf("transit decrypt item %d: %s", i, r.Error))
		}
		b, err := base64.StdEncoding.DecodeString(r.Plaintext)
		if err != nil {
			return nil, c.failed(reasonUnavailable, err)
		}
		out[i] = b
	}
	return out, nil
}

// The data key is derived under the same context as Encrypt, so a wrapped key opens for its own row only (§7.2.19, §16.16 rule 2).
func (c *Client) DataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID) ([]byte, string, int, error) {
	var resp struct {
		Data struct {
			Plaintext  string `json:"plaintext"`
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	err := c.call(ctx, "datakey/plaintext", tenantID, map[string]string{"context": derivation(tenantID, table, rowID)}, &resp)
	if err != nil {
		return nil, "", 0, err
	}
	plain, err := base64.StdEncoding.DecodeString(resp.Data.Plaintext)
	if err != nil {
		return nil, "", 0, unavailable(err)
	}
	version, err := keyVersion(resp.Data.Ciphertext)
	if err != nil {
		return nil, "", 0, err
	}
	return plain, resp.Data.Ciphertext, version, nil
}

func keyVersion(ciphertext string) (int, error) {
	var version int
	if _, err := fmt.Sscanf(ciphertext, "vault:v%d:", &version); err != nil {
		return 0, unavailable(fmt.Errorf("transit ciphertext has no key version: %w", err))
	}
	return version, nil
}

// WrapDataKey encrypts a data key under the context of another row, which transit's encrypt allows the request role
// (§16.16 rule 3), where a rewrap it does not.
func (c *Client) WrapDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plain []byte) (string, int, error) {
	wrapped, err := c.Encrypt(ctx, tenantID, table, rowID, plain)
	if err != nil {
		return "", 0, err
	}
	version, err := keyVersion(wrapped)
	return wrapped, version, err
}

func (c *Client) UnwrapDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) ([]byte, error) {
	var resp struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	err := c.call(ctx, "decrypt", tenantID, map[string]string{"ciphertext": wrapped, "context": derivation(tenantID, table, rowID)}, &resp)
	if err != nil {
		c.metrics.DecryptFailure(decryptReason(err))
		return nil, err
	}
	plain, err := base64.StdEncoding.DecodeString(resp.Data.Plaintext)
	if err != nil {
		return nil, c.failed(reasonUnavailable, err)
	}
	return plain, nil
}

func (c *Client) call(ctx context.Context, op string, tenantID uuid.UUID, body, response any) error {
	token, err := c.currentToken(ctx)
	if err != nil {
		return unavailable(err)
	}
	key := strings.ReplaceAll(c.cfg.ErasureKeyTemplate, "{tenant_id}", tenantID.String())
	err = c.peer.Do(ctx, peer.Call{
		Method: http.MethodPost, Path: fmt.Sprintf("/v1/%s/%s/%s", c.cfg.Mount, op, key), Caller: peer.Workload,
		Header: http.Header{"X-Vault-Token": {token}}, Body: body, Timeout: c.cfg.Timeout, Retries: 1, Response: response,
		KeepErrorBody: true,
	})
	if err != nil {
		return unavailable(err)
	}
	return nil
}

// The erasure key is derived, so the context binds each token to its tenant, table and row (§16.16 rule 2).
func derivation(tenantID uuid.UUID, table string, rowID uuid.UUID) string {
	return base64.StdEncoding.EncodeToString([]byte(tenantID.String() + "/" + table + "/" + rowID.String()))
}

func (c *Client) currentToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.renewAt) {
		return c.token, nil
	}
	token, ttl, err := c.login(ctx)
	if err != nil {
		return "", err
	}
	c.token, c.renewAt = token, c.now().Add(ttl*2/3)
	return token, nil
}

func (c *Client) fileToken(context.Context) (string, time.Duration, error) {
	raw, err := os.ReadFile(c.cfg.TokenFile)
	if err != nil {
		return "", 0, fmt.Errorf("read transit token: %w", err)
	}
	return strings.TrimSpace(string(raw)), time.Minute, nil
}

func (c *Client) kubernetesLogin(ctx context.Context) (string, time.Duration, error) {
	jwt, err := os.ReadFile(serviceAccountToken)
	if err != nil {
		return "", 0, fmt.Errorf("read service account token: %w", err)
	}
	var resp struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	err = c.peer.Do(ctx, peer.Call{
		Method: http.MethodPost, Path: "/v1/auth/kubernetes/login", Caller: peer.Workload,
		Body:    map[string]string{"role": c.cfg.AuthRole, "jwt": strings.TrimSpace(string(jwt))},
		Timeout: c.cfg.Timeout, Retries: 1, Response: &resp,
	})
	if err != nil {
		return "", 0, fmt.Errorf("transit login: %w", err)
	}
	return resp.Auth.ClientToken, time.Duration(resp.Auth.LeaseDuration) * time.Second, nil
}

func unavailable(err error) error {
	return errcode.Wrap(errcode.EncryptionUnavailable, "", err)
}
