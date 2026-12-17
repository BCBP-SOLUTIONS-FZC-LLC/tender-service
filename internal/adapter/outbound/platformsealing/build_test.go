package platformsealing

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	sealconfig "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealerr"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixture is the fake key service, timestamp service, augmenter and PKI behind a built Set, and the environment that
// points the library at them.
type fixture struct {
	ca       *sealtest.CA
	transit  *sealtest.Transit
	tsa      *sealtest.TSA
	aug      *sealtest.Augmenter
	rev      *sealtest.Revocation
	env      map[string]string
	settings *sealconfig.Settings
	set      *Set
	tenant   uuid.UUID
}

func writeFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	return path
}

// newEnv starts the fakes and names the library's variables for them, without building anything.
func newEnv(t *testing.T) *fixture {
	t.Helper()
	ca := sealtest.NewCA(t)
	f := &fixture{ca: ca, rev: sealtest.NewRevocation(t, ca), transit: sealtest.NewTransit(t, ca), tsa: sealtest.NewTSA(t, ca), tenant: uuid.New()}
	f.aug = sealtest.NewAugmenter(t, ca)
	f.env = map[string]string{
		"OPENBAO_ADDR": f.transit.URL, "OPENBAO_CA_FILE": f.transit.CAFile, "OPENBAO_AUTH_ROLE": f.transit.AuthRole,
		"OPENBAO_TOKEN_FILE": writeFile(t, "token", []byte(sealtest.StaticToken)), "TRANSIT_MOUNT": f.transit.Mount,
		"TRANSIT_SEALING_KEY_TEMPLATE": f.transit.SealingKeyTemplate, "TRANSIT_SEALING_CHAIN_PATH_TEMPLATE": f.transit.ChainPathTemplate,
		"TSA_URL": f.tsa.URL, "TSA_POLICY_OID": f.tsa.Policy,
		"TSA_TRUST_BUNDLE_ROOTS_FILE":             writeFile(t, "tsa-roots.pem", ca.Root.PEM),
		"TSA_TRUST_BUNDLE_INTERMEDIATES_FILE":     writeFile(t, "tsa-intermediates.pem", ca.TSAIntermediate.PEM),
		"SEALING_TRUST_BUNDLE_ROOTS_FILE":         writeFile(t, "sealing-roots.pem", ca.Root.PEM),
		"SEALING_TRUST_BUNDLE_INTERMEDIATES_FILE": writeFile(t, "sealing-intermediates.pem", ca.SealingIntermediate.PEM),
		"AUGMENTER_URL":                           f.aug.URL,
	}
	return f
}

func (f *fixture) lookup(name string) (string, bool) {
	v, ok := f.env[name]
	return v, ok
}

// newFixture builds the Set over the fakes and gives the tenant a sealable first key version.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := newEnv(t)
	var err error
	f.settings, err = sealconfig.FromLookup(f.lookup)
	require.NoError(t, err)
	f.set, err = Build(f.settings, nil)
	require.NoError(t, err)
	f.transit.WriteChain(f.tenant, 1, sealtest.ChainOptions{})
	return f
}

func TestBuildMakesEveryClientFromTheLibrarysSettings(t *testing.T) {
	f := newFixture(t)
	assert.NotNil(t, f.set.Keys)
	assert.NotNil(t, f.set.Stamps)
	assert.NotNil(t, f.set.Records)
	assert.NotNil(t, f.set.PDFs)
}

func TestBuildRefusesASettingTheLibraryRefusesAtStartUp(t *testing.T) {
	f := newEnv(t)
	settings, err := sealconfig.FromLookup(f.lookup)
	require.NoError(t, err)
	settings.Augment.URL = "ftp://augmenter"

	_, err = Build(settings, nil)
	require.ErrorIs(t, err, sealerr.ErrConfig)
	assert.ErrorContains(t, err, "augmenter")

	settings, err = sealconfig.FromLookup(f.lookup)
	require.NoError(t, err)
	settings.Transit.SealingKeyTemplate = "no-tenant-placeholder"
	_, err = Build(settings, nil)
	require.ErrorIs(t, err, sealerr.ErrConfig)
	assert.ErrorContains(t, err, "key service")
}

func TestBuildRunsWithoutASigningBundleOnlyWhenTheSettingsAllowIt(t *testing.T) {
	f := newEnv(t)
	delete(f.env, "SEALING_TRUST_BUNDLE_ROOTS_FILE")
	delete(f.env, "SEALING_TRUST_BUNDLE_INTERMEDIATES_FILE")
	_, err := sealconfig.FromLookup(f.lookup)
	require.ErrorIs(t, err, sealerr.ErrConfig, "the library requires the signing bundle")

	f.env["SEALING_ALLOW_NO_SIGNING_BUNDLE"] = "true"
	settings, err := sealconfig.FromLookup(f.lookup)
	require.NoError(t, err)
	assert.NotEmpty(t, settings.Warnings)
	_, err = Build(settings, nil)
	assert.NoError(t, err)
}

func TestProbeChecksTheTimestampServiceAndTheKeyServiceOfAProbeTenant(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	require.NoError(t, f.set.Probe(ctx, uuid.Nil), "no probe tenant leaves the key service out")
	require.NoError(t, f.set.Probe(ctx, f.tenant), "the probe tenant has a sealable key version")

	err := f.set.Probe(ctx, uuid.New())
	require.ErrorIs(t, err, sealerr.ErrSealingUnavailable, "a probe tenant with no chain")
	assert.ErrorContains(t, err, "openbao")
}
