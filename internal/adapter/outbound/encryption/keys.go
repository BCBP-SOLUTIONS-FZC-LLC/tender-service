// Package encryption is the service's adapter over platform-encryption: every erasure and document key call goes
// through the library with the pe1 context of tenant, table and row (LLD §3.10, §16.16).
package encryption

import (
	"context"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	library "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/transit"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Config names the transit engine, the two key templates and the login (LLD §16.16 rule 1, §17.7).
type Config struct {
	Addr                string
	CAFile              string
	Mount               string
	ErasureKeyTemplate  string
	DocumentKeyTemplate string
	AuthRole            string
	// TokenFile holds a static token, for a local stack only.
	TokenFile string
	// Environment overrides the environment name the library reads; empty takes the platform's.
	Environment string
	// Timeout bounds one transit call and Retries counts its retries; zero takes the library's defaults (LLD §17.7).
	Timeout time.Duration
	Retries int
	// ProbeTenant is Platform's probe tenant; the nil id skips the checks that read its keys (LLD §12.14 rule 9, §16.16
	// rule 6).
	ProbeTenant uuid.UUID
}

// WriteGate reports whether a tenant's departure has closed new encryption for it (LLD §3.10).
type WriteGate interface {
	EncryptionClosed(ctx context.Context, tenantID uuid.UUID) (bool, error)
}

// Keys encrypts and decrypts protected columns under the tenant's erasure key, and issues and unwraps the data keys of
// document objects under its document key.
type Keys struct {
	tc          *transit.Client
	templates   map[keys.Purpose]string
	probeTenant uuid.UUID
	gate        WriteGate
	metrics     port.Metrics
}

// New builds the request-serving client. The library refuses at start-up a template without exactly one {tenant_id} or
// one key named for both purposes (LLD §16.16 rule 1).
func New(cfg Config, gate WriteGate, metrics port.Metrics) (*Keys, error) {
	templates := map[keys.Purpose]string{keys.PurposeRecords: cfg.ErasureKeyTemplate, keys.PurposeDocuments: cfg.DocumentKeyTemplate}
	tc, err := transit.New(transit.Config{
		Addr: cfg.Addr, CAFile: cfg.CAFile, Mount: cfg.Mount, KeyTemplates: templates, AuthRole: cfg.AuthRole,
		TokenFile: cfg.TokenFile, Environment: cfg.Environment, Timeout: cfg.Timeout, Retries: cfg.Retries,
	})
	if err != nil {
		return nil, err
	}
	return &Keys{tc: tc, templates: templates, probeTenant: cfg.ProbeTenant, gate: gate, metrics: metrics}, nil
}

// Probe is the library's check of key access: a round trip under each purpose against the probe tenant, and a decrypt
// under the wrong row that must fail (LLD §12.14 rule 9).
func (k *Keys) Probe(ctx context.Context) error {
	_, err := library.Probe(ctx, library.ProbeTargets{Transit: k.tc, ProbeTenant: k.probeTenant, Mode: library.RoundTrip})
	return err
}

// KeyName is the name of the tenant's key of the purpose; the templates were checked by New.
func (k *Keys) KeyName(tenantID uuid.UUID, purpose keys.Purpose) string {
	name, _ := keys.KeyName(k.templates[purpose], tenantID)
	return name
}

// open refuses new encryption for a tenant whose departure closed the write gate, before any call to the engine. A gate
// that cannot be read is closed (LLD §3.10).
func (k *Keys) open(ctx context.Context, tenantID uuid.UUID) error {
	closed, err := k.gate.EncryptionClosed(ctx, tenantID)
	if err != nil {
		return err
	}
	if closed {
		return errcode.New(errcode.EncryptionUnavailable, "")
	}
	return nil
}

func (k *Keys) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plaintext []byte) (string, error) {
	b, err := keys.NewBinding(tenantID, keys.PurposeRecords, table, rowID)
	if err != nil {
		return "", answer(err)
	}
	if err := k.open(ctx, tenantID); err != nil {
		return "", err
	}
	started := time.Now()
	token, err := k.tc.Encrypt(ctx, b, plaintext)
	k.record("encrypt", started, err)
	if err != nil {
		return "", answer(err)
	}
	return string(token), nil
}

// Decrypt opens a page of protected columns of one tenant; any failed item fails the page and is counted once with the
// library's reason (LLD §16.16 rule 5).
func (k *Keys) Decrypt(ctx context.Context, tenantID uuid.UUID, items []port.Protected) ([][]byte, error) {
	if len(items) == 0 {
		return nil, nil
	}
	batch := make([]keys.DecryptItem, len(items))
	for i, it := range items {
		b, err := keys.NewBinding(tenantID, keys.PurposeRecords, it.Table, it.RowID)
		if err != nil {
			return nil, answer(err)
		}
		batch[i] = keys.DecryptItem{Binding: b, Ciphertext: it.Ciphertext}
	}
	started := time.Now()
	results, err := k.tc.DecryptBatch(ctx, batch)
	k.record("decrypt", started, err)
	if err != nil {
		return nil, k.failed(err)
	}
	out := make([][]byte, len(results))
	for i, r := range results {
		if r.Err != nil {
			return nil, k.failed(r.Err)
		}
		out[i] = r.Plaintext
	}
	return out, nil
}

// DataKey issues a new data key for one object under the tenant's document key. The plain key stays inside the
// library's type; the caller persists Wrapped and Version before it seals the first part (LLD §7.2.19 step 2).
func (k *Keys) DataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID) (*envelope.DataKey, error) {
	return k.newDataKey(ctx, keys.PurposeDocuments, tenantID, table, rowID)
}

var _ port.RecordKeys = (*Keys)(nil)

// RecordsDataKey is DataKey under the tenant's erasure key.
func (k *Keys) RecordsDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID) (*envelope.DataKey, error) {
	return k.newDataKey(ctx, keys.PurposeRecords, tenantID, table, rowID)
}

func (k *Keys) UnwrapRecordsDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error) {
	return k.unwrap(ctx, envelope.Unwrap, keys.PurposeRecords, tenantID, table, rowID, wrapped)
}

// documentTables hold the only objects under the document key, which Ingestion can decrypt: document versions and
// Deliverable file versions (LLD §3.10).
var documentTables = map[string]bool{"document_version": true, "content_version": true}

func binding(tenantID uuid.UUID, purpose keys.Purpose, table string, rowID uuid.UUID) (keys.Binding, error) {
	if purpose == keys.PurposeDocuments && !documentTables[table] {
		return keys.Binding{}, errcode.Wrap(errcode.InternalError, "", fmt.Errorf("table %q does not use the document key", table))
	}
	b, err := keys.NewBinding(tenantID, purpose, table, rowID)
	if err != nil {
		return keys.Binding{}, answer(err)
	}
	return b, nil
}

func (k *Keys) newDataKey(ctx context.Context, purpose keys.Purpose, tenantID uuid.UUID, table string, rowID uuid.UUID) (*envelope.DataKey, error) {
	b, err := binding(tenantID, purpose, table, rowID)
	if err != nil {
		return nil, err
	}
	if err := k.open(ctx, tenantID); err != nil {
		return nil, err
	}
	started := time.Now()
	key, err := envelope.NewDataKey(ctx, k.tc, b)
	k.record("data_key", started, err)
	if err != nil {
		return nil, answer(err)
	}
	return key, nil
}

// UnwrapDataKey opens the wrapped data key of the object of the row it was wrapped for. Decryption stays allowed for a
// departing tenant (LLD §3.10).
func (k *Keys) UnwrapDataKey(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error) {
	return k.unwrap(ctx, envelope.Unwrap, keys.PurposeDocuments, tenantID, table, rowID, wrapped)
}

func (k *Keys) UnwrapDataKeyForResume(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error) {
	return k.unwrap(ctx, envelope.UnwrapForResume, keys.PurposeDocuments, tenantID, table, rowID, wrapped)
}

type unwrapper func(context.Context, keys.Decrypter, keys.Binding, keys.WrappedKey) (*envelope.DataKey, error)

func (k *Keys) unwrap(ctx context.Context, open unwrapper, purpose keys.Purpose, tenantID uuid.UUID, table string, rowID uuid.UUID, wrapped string) (*envelope.DataKey, error) {
	b, err := binding(tenantID, purpose, table, rowID)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	key, err := open(ctx, k.tc, b, keys.WrappedKey(wrapped))
	k.record("unwrap", started, err)
	if err != nil {
		return nil, k.failed(err)
	}
	return key, nil
}

// Rebind wraps an object's data key again for another row of the same tenant; the object bytes do not change (LLD
// §7.2.7 step 3).
func (k *Keys) Rebind(ctx context.Context, tenantID uuid.UUID, fromTable string, fromRow uuid.UUID, toTable string, toRow uuid.UUID,
	wrapped string,
) (string, int, error) {
	from, err := binding(tenantID, keys.PurposeDocuments, fromTable, fromRow)
	if err != nil {
		return "", 0, err
	}
	to, err := binding(tenantID, keys.PurposeDocuments, toTable, toRow)
	if err != nil {
		return "", 0, err
	}
	// The second half of a rebind is an encrypt, so the write gate applies (LLD §3.10).
	if err := k.open(ctx, tenantID); err != nil {
		return "", 0, err
	}
	started := time.Now()
	moved, version, err := envelope.Rebind(ctx, k.tc, from, to, keys.WrappedKey(wrapped))
	k.record("rebind", started, err)
	if err != nil {
		return "", 0, k.failed(err)
	}
	return string(moved), version, nil
}

// record puts one transit call on the dependency metric (LLD §13.1): an error when the engine gave no answer, a failure
// when it refused.
func (k *Keys) record(operation string, started time.Time, err error) {
	r, ok := k.metrics.(interface {
		DependencyRequest(dependency, operation, outcome string, d time.Duration)
	})
	if !ok {
		return
	}
	outcome := "success"
	switch {
	case encerr.Retryable(err):
		outcome = "error"
	case err != nil:
		outcome = "failure"
	}
	r.DependencyRequest("openbao", operation, outcome, time.Since(started))
}

// failed counts a failed decrypt or unwrap with the library's reason and gives its answer.
func (k *Keys) failed(err error) error {
	if encerr.IsRuntime(err) {
		k.metrics.DecryptFailure(string(encerr.ReasonOf(err)))
	}
	return answer(err)
}

// answer maps a library failure to the catalogue: the four runtime kinds answer 503 ENCRYPTION_UNAVAILABLE, and a
// refused call is a service defect, 500 INTERNAL_ERROR (LLD §16.16 rule 5).
func answer(err error) error {
	if encerr.IsRuntime(err) {
		return errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	return errcode.Wrap(errcode.InternalError, "", err)
}
