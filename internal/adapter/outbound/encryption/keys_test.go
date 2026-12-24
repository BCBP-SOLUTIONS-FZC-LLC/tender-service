package encryption

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/enctest"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const (
	erasureTemplate  = "tender-erasure-{tenant_id}"
	documentTemplate = "tender-document-{tenant_id}"
)

// gate is a write gate whose answer the test sets per tenant.
type gate struct {
	closed map[uuid.UUID]bool
	err    error
	asked  int
}

func (g *gate) EncryptionClosed(_ context.Context, tenantID uuid.UUID) (bool, error) {
	g.asked++
	return g.closed[tenantID], g.err
}

// failures counts the failed decrypts by reason.
type failures struct {
	port.NopMetrics
	reasons []string
}

func (f *failures) DecryptFailure(reason string) { f.reasons = append(f.reasons, reason) }

// calls records the dependency metric's labels beside the failed decrypts.
type calls struct {
	failures
	seen []string
}

func (c *calls) DependencyRequest(dependency, operation, outcome string, _ time.Duration) {
	c.seen = append(c.seen, dependency+" "+operation+" "+outcome)
}

func TestEveryEngineCallIsRecordedOnTheDependencyMetric(t *testing.T) {
	r := newRig(t)
	m := &calls{}
	r.keys.metrics = m
	ctx, row := context.Background(), uuid.New()

	token, err := r.keys.Encrypt(ctx, r.tenant, "tender", row, []byte("x"))
	require.NoError(t, err)
	_, err = r.keys.Decrypt(ctx, r.tenant, []port.Protected{{Table: "tender", RowID: row, Ciphertext: token}})
	require.NoError(t, err)
	key, err := r.keys.DataKey(ctx, r.tenant, "document_version", row)
	require.NoError(t, err)
	_, _, err = r.keys.Rebind(ctx, r.tenant, "document_version", row, "document_version", uuid.New(), string(key.Wrapped()))
	require.NoError(t, err)
	_, err = r.keys.UnwrapDataKey(ctx, r.tenant, "document_version", row, string(key.Wrapped()))
	require.NoError(t, err)
	r.fake.Inject(enctest.FaultOutage, 5, "encrypt")
	_, err = r.keys.Encrypt(ctx, r.tenant, "tender", row, []byte("x"))
	require.Error(t, err)

	assert.Equal(t, []string{
		"openbao encrypt success", "openbao decrypt success", "openbao data_key success", "openbao rebind success",
		"openbao unwrap success", "openbao encrypt error",
	}, m.seen)
}

type rig struct {
	fake    *enctest.Transit
	keys    *Keys
	gate    *gate
	metrics *failures
	tenant  uuid.UUID
}

func newRig(t *testing.T) *rig {
	t.Helper()
	fake := enctest.NewTransit(t)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("test-token"), 0o600))
	fake.AllowStaticToken("test-token", "tender-service")
	r := &rig{fake: fake, gate: &gate{closed: map[uuid.UUID]bool{}}, metrics: &failures{}, tenant: uuid.New()}
	fake.CreateKey(strings.ReplaceAll(erasureTemplate, "{tenant_id}", r.tenant.String()), true)
	fake.CreateKey(strings.ReplaceAll(documentTemplate, "{tenant_id}", r.tenant.String()), true)
	k, err := New(Config{
		Addr: fake.URL(), CAFile: fake.CAFile(), Mount: fake.Mount(), ErasureKeyTemplate: erasureTemplate,
		DocumentKeyTemplate: documentTemplate, TokenFile: token, Environment: "local",
	}, r.gate, r.metrics)
	require.NoError(t, err)
	r.keys = k
	return r
}

func TestProbeChecksBothPurposesAgainstTheProbeTenant(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	build := func(probe uuid.UUID) *Keys {
		token := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(token, []byte("test-token"), 0o600))
		k, err := New(Config{
			Addr: r.fake.URL(), CAFile: r.fake.CAFile(), Mount: r.fake.Mount(), ErasureKeyTemplate: erasureTemplate,
			DocumentKeyTemplate: documentTemplate, TokenFile: token, Environment: "local", ProbeTenant: probe,
		}, r.gate, r.metrics)
		require.NoError(t, err)
		return k
	}

	require.NoError(t, build(uuid.Nil).Probe(ctx))
	assert.Empty(t, r.fake.Requests(), "with no probe tenant the key checks are skipped")

	require.NoError(t, build(r.tenant).Probe(ctx))
	assert.Equal(t, 2, r.fake.Count("encrypt"), "one round trip under each purpose")

	require.Error(t, build(uuid.New()).Probe(ctx), "the probe tenant's keys are missing")
	assert.Zero(t, r.gate.asked, "the probe is no tenant's write")
}

func TestEncryptAndDecryptARowsProtectedColumn(t *testing.T) {
	r := newRig(t)
	row := uuid.New()
	token, err := r.keys.Encrypt(context.Background(), r.tenant, "contact", row, []byte("alice@example.com"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(token, "vault:v1:"), "a transit token with its key version")

	got, err := r.keys.Decrypt(context.Background(), r.tenant, []port.Protected{{Table: "contact", RowID: row, Ciphertext: token}})
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("alice@example.com")}, got)
	assert.Equal(t, 1, r.fake.Count("encrypt"))
}

func TestDecryptOfNothingCallsNothing(t *testing.T) {
	r := newRig(t)
	got, err := r.keys.Decrypt(context.Background(), r.tenant, nil)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Zero(t, r.fake.Count("decrypt"))
}

func TestATokenOpensOnlyForItsOwnRow(t *testing.T) {
	r := newRig(t)
	token, err := r.keys.Encrypt(context.Background(), r.tenant, "contact", uuid.New(), []byte("secret"))
	require.NoError(t, err)

	_, err = r.keys.Decrypt(context.Background(), r.tenant, []port.Protected{{Table: "contact", RowID: uuid.New(), Ciphertext: token}})
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Equal(t, []string{"tampered"}, r.metrics.reasons, "a token under another row's context fails authentication (§3.10)")
}

func TestAFailedDecryptIsCountedOnceWithTheLibrarysReason(t *testing.T) {
	r := newRig(t)
	gone := uuid.New()
	_, err := r.keys.Decrypt(context.Background(), gone, []port.Protected{{Table: "contact", RowID: uuid.New(), Ciphertext: "vault:v1:AAAA"}})
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Len(t, r.metrics.reasons, 1, "one count for the failed batch (§16.16 rule 5)")
}

func TestTheWriteGateRefusesEncryptionForADepartingTenantBeforeTheEngine(t *testing.T) {
	r := newRig(t)
	r.gate.closed[r.tenant] = true

	_, err := r.keys.Encrypt(context.Background(), r.tenant, "contact", uuid.New(), []byte("x"))
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Zero(t, r.fake.Count("encrypt"), "the engine is not called for a departing tenant (§3.10)")
}

func TestTheWriteGateAllowsDecryptionForADepartingTenant(t *testing.T) {
	r := newRig(t)
	row := uuid.New()
	token, err := r.keys.Encrypt(context.Background(), r.tenant, "contact", row, []byte("kept"))
	require.NoError(t, err)
	r.gate.closed[r.tenant] = true
	asked := r.gate.asked

	got, err := r.keys.Decrypt(context.Background(), r.tenant, []port.Protected{{Table: "contact", RowID: row, Ciphertext: token}})
	require.NoError(t, err, "the export and the departure steps still read (§3.10)")
	assert.Equal(t, [][]byte{[]byte("kept")}, got)
	assert.Equal(t, asked, r.gate.asked, "a decrypt does not ask the gate")
}

func TestAWriteGateThatCannotBeReadRefusesEncryption(t *testing.T) {
	r := newRig(t)
	r.gate.err = errors.New("database down")
	_, err := r.keys.Encrypt(context.Background(), r.tenant, "contact", uuid.New(), []byte("x"))
	require.Error(t, err)
	assert.Zero(t, r.fake.Count("encrypt"), "an unread gate is closed")
}

func TestAnEngineOutageAnswersEncryptionUnavailable(t *testing.T) {
	r := newRig(t)
	r.fake.Inject(enctest.FaultOutage, 5, "encrypt")
	_, err := r.keys.Encrypt(context.Background(), r.tenant, "contact", uuid.New(), []byte("x"))
	requireCode(t, err, errcode.EncryptionUnavailable)
}

func TestARefusedCallIsAServiceDefect(t *testing.T) {
	r := newRig(t)
	_, err := r.keys.Encrypt(context.Background(), uuid.Nil, "contact", uuid.New(), []byte("x"))
	requireCode(t, err, errcode.InternalError)
	assert.Zero(t, r.fake.Count("encrypt"), "the library refuses a binding with no tenant before any call")
}

func TestNewRefusesABadConfiguration(t *testing.T) {
	fake := enctest.NewTransit(t)
	for name, cfg := range map[string]Config{
		"one key for both purposes":     {Addr: fake.URL(), Mount: "transit", ErasureKeyTemplate: erasureTemplate, DocumentKeyTemplate: erasureTemplate, Environment: "local", TokenFile: "x"},
		"a template without the tenant": {Addr: fake.URL(), Mount: "transit", ErasureKeyTemplate: "tender-erasure", DocumentKeyTemplate: documentTemplate, Environment: "local", TokenFile: "x"},
	} {
		_, err := New(cfg, &gate{}, port.NopMetrics{})
		assert.Error(t, err, name)
	}
}

func TestKeyNamesFollowTheTemplates(t *testing.T) {
	r := newRig(t)
	assert.Equal(t, "tender-erasure-"+r.tenant.String(), r.keys.KeyName(r.tenant, keys.PurposeRecords))
	assert.Equal(t, "tender-document-"+r.tenant.String(), r.keys.KeyName(r.tenant, keys.PurposeDocuments))
}

func TestADataKeyIsIssuedUnderTheDocumentKeyAndUnwrapsForItsRowOnly(t *testing.T) {
	r := newRig(t)
	version := uuid.New()
	key, err := r.keys.DataKey(context.Background(), r.tenant, "document_version", version)
	require.NoError(t, err)
	defer key.Close()
	assert.True(t, strings.HasPrefix(string(key.Wrapped()), "vault:v1:"), "only the wrapped key leaves the library (§7.2.19 step 2)")
	assert.Equal(t, 1, key.Version())
	sealed, err := envelope.SealPart(key, 1, []byte("part one"))
	require.NoError(t, err)

	again, err := r.keys.UnwrapDataKey(context.Background(), r.tenant, "document_version", version, string(key.Wrapped()))
	require.NoError(t, err)
	defer again.Close()
	plain, err := envelope.OpenPart(again, 1, sealed)
	require.NoError(t, err)
	assert.Equal(t, []byte("part one"), plain)

	_, err = r.keys.UnwrapDataKey(context.Background(), r.tenant, "document_version", uuid.New(), string(key.Wrapped()))
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Equal(t, []string{"tampered"}, r.metrics.reasons, "a wrapped key is bound to its row (§7.2.19 binding)")
}

func TestOnlyAKeyUnwrappedForResumeSeals(t *testing.T) {
	r := newRig(t)
	ctx, row := context.Background(), uuid.New()
	key, err := r.keys.DataKey(ctx, r.tenant, "document_version", row)
	require.NoError(t, err)
	wrapped := string(key.Wrapped())
	key.Close()

	read, err := r.keys.UnwrapDataKey(ctx, r.tenant, "document_version", row, wrapped)
	require.NoError(t, err)
	defer read.Close()
	_, err = envelope.SealPart(read, 1, []byte("part one"))
	require.Error(t, err, "a key unwrapped to read seals nothing (§7.2.19 step 4)")

	resumed, err := r.keys.UnwrapDataKeyForResume(ctx, r.tenant, "document_version", row, wrapped)
	require.NoError(t, err)
	defer resumed.Close()
	sealed, err := envelope.SealPart(resumed, 1, []byte("part one"))
	require.NoError(t, err)
	plain, err := envelope.OpenPart(read, 1, sealed)
	require.NoError(t, err)
	assert.Equal(t, []byte("part one"), plain)

	_, err = r.keys.UnwrapDataKeyForResume(ctx, r.tenant, "document_version", uuid.New(), wrapped)
	requireCode(t, err, errcode.EncryptionUnavailable)
	_, err = r.keys.UnwrapDataKeyForResume(ctx, uuid.Nil, "document_version", row, wrapped)
	requireCode(t, err, errcode.InternalError)
}

func TestTheWriteGateRefusesANewDataKeyForADepartingTenant(t *testing.T) {
	r := newRig(t)
	r.gate.closed[r.tenant] = true
	_, err := r.keys.DataKey(context.Background(), r.tenant, "document_version", uuid.New())
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Zero(t, r.fake.Count("datakey"), "no data key for a departing tenant (§3.10)")
}

func TestARebindMovesTheWrappedKeyToAnotherRow(t *testing.T) {
	r := newRig(t)
	from, to := uuid.New(), uuid.New()
	key, err := r.keys.DataKey(context.Background(), r.tenant, "document_version", from)
	require.NoError(t, err)
	sealed, err := envelope.SealPart(key, 1, []byte("moved"))
	require.NoError(t, err)
	key.Close()

	wrapped, version, err := r.keys.Rebind(context.Background(), r.tenant, "document_version", from, "document_version", to, string(key.Wrapped()))
	require.NoError(t, err)
	assert.Equal(t, 1, version)
	moved, err := r.keys.UnwrapDataKey(context.Background(), r.tenant, "document_version", to, wrapped)
	require.NoError(t, err, "the new row opens the same object bytes (§7.2.7 step 3)")
	defer moved.Close()
	plain, err := envelope.OpenPart(moved, 1, sealed)
	require.NoError(t, err)
	assert.Equal(t, []byte("moved"), plain)
}

func TestARebindForADepartingTenantIsRefused(t *testing.T) {
	r := newRig(t)
	from := uuid.New()
	key, err := r.keys.DataKey(context.Background(), r.tenant, "document_version", from)
	require.NoError(t, err)
	key.Close()
	r.gate.closed[r.tenant] = true
	_, _, err = r.keys.Rebind(context.Background(), r.tenant, "document_version", from, "document_version", uuid.New(), string(key.Wrapped()))
	requireCode(t, err, errcode.EncryptionUnavailable)
}

func TestEveryCallRefusesABindingWithNoTenantBeforeTheEngine(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	calls := map[string]func() error{
		"decrypt": func() error {
			_, err := r.keys.Decrypt(ctx, uuid.Nil, []port.Protected{{Table: "contact", RowID: uuid.New(), Ciphertext: "vault:v1:AAAA"}})
			return err
		},
		"data key": func() error { _, err := r.keys.DataKey(ctx, uuid.Nil, "document_version", uuid.New()); return err },
		"unwrap": func() error {
			_, err := r.keys.UnwrapDataKey(ctx, uuid.Nil, "document_version", uuid.New(), "vault:v1:AAAA")
			return err
		},
		"rebind from": func() error {
			_, _, err := r.keys.Rebind(ctx, uuid.Nil, "document_version", uuid.New(), "document_version", uuid.New(), "vault:v1:AAAA")
			return err
		},
		"rebind to": func() error {
			_, _, err := r.keys.Rebind(ctx, r.tenant, "document_version", uuid.New(), "", uuid.New(), "vault:v1:AAAA")
			return err
		},
	}
	for name, call := range calls {
		requireCode(t, call(), errcode.InternalError)
		assert.Empty(t, r.fake.Requests(), name)
	}
}

func TestEngineFailuresOfDecryptAndDataKeyAnswerEncryptionUnavailable(t *testing.T) {
	r := newRig(t)
	r.fake.Inject(enctest.FaultOutage, 5, "decrypt", "datakey")
	_, err := r.keys.Decrypt(context.Background(), r.tenant, []port.Protected{{Table: "contact", RowID: uuid.New(), Ciphertext: "vault:v1:AAAA"}})
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Equal(t, []string{"engine_unavailable"}, r.metrics.reasons)
	_, err = r.keys.DataKey(context.Background(), r.tenant, "document_version", uuid.New())
	requireCode(t, err, errcode.EncryptionUnavailable)
}

func TestARebindOfADamagedWrappedKeyIsCounted(t *testing.T) {
	r := newRig(t)
	_, _, err := r.keys.Rebind(context.Background(), r.tenant, "document_version", uuid.New(), "document_version", uuid.New(), "not-a-wrapped-key")
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Equal(t, []string{"tampered"}, r.metrics.reasons, "a malformed wrapped key is damaged data (§16.16 rule 5)")
}

func TestARecordsDataKeyIsUnderTheErasureKeyAndOpensForItsRowOnly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	row := uuid.New()
	key, err := r.keys.RecordsDataKey(ctx, r.tenant, "pricing_handoff", row)
	require.NoError(t, err)
	defer key.Close()
	sealed, err := envelope.SealPart(key, 1, []byte("vendor prices"))
	require.NoError(t, err)

	again, err := r.keys.UnwrapRecordsDataKey(ctx, r.tenant, "pricing_handoff", row, string(key.Wrapped()))
	require.NoError(t, err)
	defer again.Close()
	plain, err := envelope.OpenPart(again, 1, sealed)
	require.NoError(t, err)
	assert.Equal(t, []byte("vendor prices"), plain)

	_, err = r.keys.UnwrapRecordsDataKey(ctx, r.tenant, "pricing_handoff", uuid.New(), string(key.Wrapped()))
	requireCode(t, err, errcode.EncryptionUnavailable)
}

func TestARecordsDataKeyIsRefusedForADepartingTenantAndOnAnOutage(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_, err := r.keys.RecordsDataKey(ctx, uuid.Nil, "pricing_handoff", uuid.New())
	requireCode(t, err, errcode.InternalError)
	_, err = r.keys.UnwrapRecordsDataKey(ctx, uuid.Nil, "pricing_handoff", uuid.New(), "vault:v1:x")
	requireCode(t, err, errcode.InternalError)
	r.gate.closed[r.tenant] = true
	_, err = r.keys.RecordsDataKey(ctx, r.tenant, "pricing_handoff", uuid.New())
	requireCode(t, err, errcode.EncryptionUnavailable)
	assert.Zero(t, r.fake.Count("datakey"))
	delete(r.gate.closed, r.tenant)
	r.fake.Inject(enctest.FaultOutage, 5, "datakey")
	_, err = r.keys.RecordsDataKey(ctx, r.tenant, "pricing_handoff", uuid.New())
	requireCode(t, err, errcode.EncryptionUnavailable)
}

// The Ingestion service holds decrypt on the document key, so only the files it may read use it (LLD §3.10).
func TestOnlyDocumentVersionsAndDeliverableFileVersionsUseTheDocumentKey(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for _, table := range []string{"document_version", "content_version"} {
		key, err := r.keys.DataKey(ctx, r.tenant, table, uuid.New())
		require.NoError(t, err, table)
		key.Close()
	}
	issued := r.fake.Count("datakey")
	records := []string{"artifact", "submission_record", "submission_package", "privacy_request", "pricing_handoff", "departure_record"}
	for _, table := range records {
		row := uuid.New()
		_, err := r.keys.DataKey(ctx, r.tenant, table, row)
		requireCode(t, err, errcode.InternalError)
		_, err = r.keys.UnwrapDataKey(ctx, r.tenant, table, row, "vault:v1:AAAA")
		requireCode(t, err, errcode.InternalError)
		_, err = r.keys.UnwrapDataKeyForResume(ctx, r.tenant, table, row, "vault:v1:AAAA")
		requireCode(t, err, errcode.InternalError)
		_, _, err = r.keys.Rebind(ctx, r.tenant, table, row, "document_version", uuid.New(), "vault:v1:AAAA")
		requireCode(t, err, errcode.InternalError)
		_, _, err = r.keys.Rebind(ctx, r.tenant, "document_version", uuid.New(), table, row, "vault:v1:AAAA")
		requireCode(t, err, errcode.InternalError)
	}
	assert.Equal(t, issued, r.fake.Count("datakey"), "no key is asked for under the document key")
}

func requireCode(t *testing.T, err error, code errcode.Code) {
	t.Helper()
	require.Error(t, err)
	e, ok := errcode.As(err)
	require.True(t, ok, "%v is not a catalogue error", err)
	assert.Equal(t, code.Name(), e.Code.Name())
}
