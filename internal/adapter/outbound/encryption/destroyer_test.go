package encryption

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/enctest"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/erasure"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// fakeDestroyer is the library's destroyer with the answers a test sets and the calls it saw.
type fakeDestroyer struct {
	names     map[keys.Purpose]string
	answer    []erasure.Destroyed
	err       error
	tenant    uuid.UUID
	destroyed []erasure.RegisterRecord
	reapplied []erasure.RegisterRecord
}

func (f *fakeDestroyer) KeyNames(uuid.UUID) map[keys.Purpose]string { return f.names }

func (f *fakeDestroyer) Destroy(_ context.Context, tenant uuid.UUID, records []erasure.RegisterRecord) ([]erasure.Destroyed, error) {
	f.tenant, f.destroyed = tenant, records
	return f.answer, f.err
}

func (f *fakeDestroyer) Reapply(_ context.Context, records []erasure.RegisterRecord) ([]erasure.Destroyed, error) {
	f.reapplied = records
	return f.answer, f.err
}

func destroyerRows(tenant uuid.UUID) []lifecycle.KeyDestruction {
	approved := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	confirmed := approved.Add(time.Minute)
	authorised := uuid.New()
	return []lifecycle.KeyDestruction{
		{ID: uuid.New(), TenantID: tenant, Purpose: lifecycle.KeyPurposeRecords, KeyName: "erasure-key", Reason: lifecycle.ReasonTenantDeparture, AuthorizedBy: authorised, ApprovedAt: approved, DestroyedAt: &confirmed},
		{ID: uuid.New(), TenantID: tenant, Purpose: lifecycle.KeyPurposeDocuments, KeyName: "document-key", Reason: lifecycle.ReasonTenantDeparture, AuthorizedBy: authorised, ApprovedAt: approved},
	}
}

func TestDestroyerKeyNamesAreKeyedByPurposeName(t *testing.T) {
	d := &Destroyer{d: &fakeDestroyer{names: map[keys.Purpose]string{keys.PurposeRecords: "erasure-key", keys.PurposeDocuments: "document-key"}}}
	assert.Equal(t, map[string]string{lifecycle.KeyPurposeRecords: "erasure-key", lifecycle.KeyPurposeDocuments: "document-key"}, d.KeyNames(uuid.New()),
		"the register's purposes are the library's purpose names")
}

func TestDestroyerPassesTheRowsAsDestroyRecordsAndMapsEachOutcomeBack(t *testing.T) {
	tenant := uuid.New()
	rows := destroyerRows(tenant)
	at := time.Date(2027, 2, 1, 0, 2, 0, 0, time.UTC)
	f := &fakeDestroyer{answer: []erasure.Destroyed{
		{RecordID: rows[0].ID, ConfirmedAt: at},
		{RecordID: rows[1].ID, AlreadyAbsent: true, ConfirmedAt: at},
	}}
	got, err := (&Destroyer{d: f}).Destroy(context.Background(), tenant, rows)
	require.NoError(t, err)

	assert.Equal(t, tenant, f.tenant)
	require.Len(t, f.destroyed, 2)
	assert.Equal(t, erasure.RegisterRecord{
		ID: rows[0].ID, Tenant: tenant, Purpose: keys.PurposeRecords, KeyName: "erasure-key", Operation: "destroy",
		Reason: lifecycle.ReasonTenantDeparture, AuthorizedBy: rows[0].AuthorizedBy, ApprovedAt: rows[0].ApprovedAt, ConfirmedAt: *rows[0].DestroyedAt,
	}, f.destroyed[0], "a confirmed row carries its confirmation")
	assert.True(t, f.destroyed[1].ConfirmedAt.IsZero(), "an unconfirmed row has none")
	assert.Equal(t, keys.PurposeDocuments, f.destroyed[1].Purpose)
	assert.Equal(t, []lifecycle.KeyOutcome{
		{RowID: rows[0].ID, ConfirmedAt: at},
		{RowID: rows[1].ID, AlreadyAbsent: true, ConfirmedAt: at},
	}, got)
}

func TestDestroyerAnswersTheFailureClassOfAKeyAndTheCallsError(t *testing.T) {
	tenant := uuid.New()
	rows := destroyerRows(tenant)
	down := encerr.New(encerr.ReasonEngineUnavailable, errors.New("connection refused"))
	f := &fakeDestroyer{err: down, answer: []erasure.Destroyed{
		{RecordID: rows[0].ID, ConfirmedAt: time.Date(2027, 2, 1, 0, 2, 0, 0, time.UTC)},
		{RecordID: rows[1].ID, Err: down},
	}}
	got, err := (&Destroyer{d: f}).Destroy(context.Background(), tenant, rows)
	require.ErrorIs(t, err, down)
	require.Len(t, got, 2)
	assert.Empty(t, got[0].ErrClass)
	assert.Equal(t, string(encerr.ReasonEngineUnavailable), got[1].ErrClass)
	assert.Equal(t, down, got[1].Err)
	assert.True(t, got[1].ConfirmedAt.IsZero())
}

func TestDestroyerReappliesTheRowsAndMapsTheKeyFoundPresent(t *testing.T) {
	rows := destroyerRows(uuid.New())[:1]
	f := &fakeDestroyer{answer: []erasure.Destroyed{{RecordID: rows[0].ID, FoundPresent: true, ConfirmedAt: time.Date(2027, 2, 2, 0, 0, 0, 0, time.UTC)}}}
	got, err := (&Destroyer{d: f}).Reapply(context.Background(), rows)
	require.NoError(t, err)
	require.Len(t, f.reapplied, 1)
	assert.Equal(t, "destroy", f.reapplied[0].Operation)
	assert.Equal(t, *rows[0].DestroyedAt, f.reapplied[0].ConfirmedAt, "Reapply needs the confirmation the register holds")
	require.Len(t, got, 1)
	assert.True(t, got[0].FoundPresent)
	assert.Equal(t, rows[0].ID, got[0].RowID)
}

// probeRig is a destroyer over the fake key store, with the keys of the tenants named and the rows that destroy tenant.
func probeRig(t *testing.T, probe uuid.UUID, withKeys ...uuid.UUID) (*enctest.Transit, *Destroyer) {
	t.Helper()
	fake := enctest.NewTransit(t)
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("test-token"), 0o600))
	fake.AllowStaticToken("test-token", "tender-service")
	for _, tenant := range withKeys {
		fake.CreateKey(strings.ReplaceAll(erasureTemplate, "{tenant_id}", tenant.String()), true)
		fake.CreateKey(strings.ReplaceAll(documentTemplate, "{tenant_id}", tenant.String()), true)
	}
	d, err := NewDestroyer(Config{
		Addr: fake.URL(), CAFile: fake.CAFile(), Mount: fake.Mount(), ErasureKeyTemplate: erasureTemplate,
		DocumentKeyTemplate: documentTemplate, TokenFile: token, Environment: "local", ProbeTenant: probe,
	})
	require.NoError(t, err)
	return fake, d
}

func departureRows(d *Destroyer, tenant uuid.UUID) []lifecycle.KeyDestruction {
	rows := destroyerRows(tenant)
	names := d.KeyNames(tenant)
	for i := range rows {
		rows[i].KeyName, rows[i].DestroyedAt = names[rows[i].Purpose], nil
		rows[i].ApprovedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return rows
}

// keysRead names the keys the store was asked about, in order.
func keysRead(fake *enctest.Transit) []string {
	var out []string
	for _, r := range fake.Requests() {
		if r.Key != "" {
			out = append(out, r.Key)
		}
	}
	return out
}

func TestAnAbsentKeyCountsAsDestroyedOnlyAfterTheProbeTenantsKeyWasRead(t *testing.T) {
	probe, tenant := uuid.New(), uuid.New()
	fake, d := probeRig(t, probe, probe)
	got, err := d.Destroy(context.Background(), tenant, departureRows(d, tenant))
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, o := range got {
		assert.True(t, o.AlreadyAbsent)
		assert.False(t, o.ConfirmedAt.IsZero())
	}
	own, other := d.KeyNames(tenant), d.KeyNames(probe)
	assert.Equal(t, []string{
		own[lifecycle.KeyPurposeRecords], other[lifecycle.KeyPurposeRecords],
		own[lifecycle.KeyPurposeDocuments], other[lifecycle.KeyPurposeDocuments],
	}, keysRead(fake))
}

func TestAnAbsentKeyStaysUnconfirmedWhenTheProbeTenantsKeyIsMissingToo(t *testing.T) {
	probe, tenant := uuid.New(), uuid.New()
	_, d := probeRig(t, probe)
	got, err := d.Destroy(context.Background(), tenant, departureRows(d, tenant))
	require.Error(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, string(encerr.ReasonKeyMisconfigured), got[0].ErrClass)
	for _, o := range got {
		assert.False(t, o.AlreadyAbsent)
		assert.True(t, o.ConfirmedAt.IsZero())
	}
}

func TestTheProbeTenantIsNeverDestroyed(t *testing.T) {
	probe := uuid.New()
	fake, d := probeRig(t, probe, probe)
	_, err := d.Destroy(context.Background(), probe, departureRows(d, probe))
	require.Error(t, err)
	assert.Equal(t, encerr.ReasonInvalidInput, encerr.ReasonOf(err))
	for _, name := range d.KeyNames(probe) {
		assert.True(t, fake.KeyExists(name), name)
	}
}

func TestWithNoProbeTenantAnAbsentKeyCountsAsDestroyed(t *testing.T) {
	tenant := uuid.New()
	fake, d := probeRig(t, uuid.Nil)
	got, err := d.Destroy(context.Background(), tenant, departureRows(d, tenant))
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.True(t, got[0].AlreadyAbsent)
	own := d.KeyNames(tenant)
	assert.Equal(t, []string{own[lifecycle.KeyPurposeRecords], own[lifecycle.KeyPurposeDocuments]}, keysRead(fake), "no other key is read")
}

func TestNewDestroyerBuildsFromAKeyStoreSettingsAndRefusesABadOne(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(token, []byte("test-token"), 0o600))
	good := Config{
		Addr: "http://127.0.0.1:1", Mount: "transit", ErasureKeyTemplate: erasureTemplate, DocumentKeyTemplate: documentTemplate,
		TokenFile: token, Environment: "local",
	}
	d, err := NewDestroyer(good)
	require.NoError(t, err)
	tenant := uuid.New()
	names := d.KeyNames(tenant)
	assert.Equal(t, "tender-erasure-"+tenant.String(), names[lifecycle.KeyPurposeRecords])
	assert.Equal(t, "tender-document-"+tenant.String(), names[lifecycle.KeyPurposeDocuments])

	cases := map[string]func(*Config){
		"one key for both purposes":     func(c *Config) { c.DocumentKeyTemplate = c.ErasureKeyTemplate },
		"a template without the tenant": func(c *Config) { c.ErasureKeyTemplate = "tender-erasure" },
		"a plain address in production": func(c *Config) { c.Environment = "prod" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := good
			mutate(&cfg)
			_, err := NewDestroyer(cfg)
			require.Error(t, err)
		})
	}
}
