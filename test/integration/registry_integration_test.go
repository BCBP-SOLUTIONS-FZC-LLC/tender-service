//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/glue"
	gluetypes "github.com/aws/aws-sdk-go-v2/service/glue/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/eventbus"
)

// flociEndpoint starts the AWS emulator once for the tests of this file; each test registers its own registry.
var flociEndpoint = sync.OnceValues(func() (string, error) {
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "floci/floci:2.1.0-compat@sha256:bb98b11f837bdacdda21ce6635a0773509e50aa471c35be9332a9efef502127c", ExposedPorts: []string{"4566/tcp"},
			Env:        map[string]string{"FLOCI_DEFAULT_REGION": "ap-south-1", "FLOCI_DEFAULT_ACCOUNT_ID": "000000000000"},
			WaitingFor: wait.ForExec([]string{"aws", "--region", "ap-south-1", "sqs", "list-queues"}).WithStartupTimeout(3 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		return "", fmt.Errorf("floci: %w", err)
	}
	return c.PortEndpoint(ctx, "4566/tcp", "http")
})

// registryClient is a Glue client of the emulator and a registry of this test's own.
func registryClient(t *testing.T) (*glue.Client, string) {
	t.Helper()
	endpoint, err := flociEndpoint()
	require.NoError(t, err)
	client := glue.New(glue.Options{
		Region: "ap-south-1", BaseEndpoint: aws.String(endpoint), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
	})
	name := "tender-events-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	_, err = client.CreateRegistry(t.Context(), &glue.CreateRegistryInput{RegistryName: aws.String(name)})
	require.NoError(t, err)
	return client, name
}

func createSchema(t *testing.T, client *glue.Client, registry, name, definition string) string {
	t.Helper()
	out, err := client.CreateSchema(t.Context(), &glue.CreateSchemaInput{
		RegistryId: &gluetypes.RegistryId{RegistryName: aws.String(registry)}, SchemaName: aws.String(name),
		DataFormat: gluetypes.DataFormatJson, Compatibility: gluetypes.CompatibilityNone, SchemaDefinition: aws.String(definition),
	})
	require.NoError(t, err)
	return aws.ToString(out.SchemaVersionId)
}

func TestRegistryResolvesEveryProducedEventToTheVersionRegisteredForIt(t *testing.T) {
	client, registry := registryClient(t)
	produced, err := apispec.Produced()
	require.NoError(t, err)
	definitions, err := eventbus.Definitions(produced)
	require.NoError(t, err)
	versions := map[string]string{}
	for _, name := range produced {
		versions[name] = createSchema(t, client, registry, name, definitions[name])
	}

	codec, err := eventbus.NewCodec(t.Context(), eventbus.NewRegistry(client, time.Minute), registry, produced)

	require.NoError(t, err)
	for _, name := range produced {
		framed, schemaID, err := codec.Encode(t.Context(), name, []byte(`{}`))
		require.NoError(t, err, name)
		assert.Equal(t, versions[name], schemaID, name)
		assert.Equal(t, uuid.MustParse(versions[name]), uuid.UUID(framed[2:18]), name)
	}
}

func TestRegistryResolvesByContentWhenALaterVersionIsRegistered(t *testing.T) {
	client, registry := registryClient(t)
	definitions, err := eventbus.Definitions([]string{"TenderActivated"})
	require.NoError(t, err)
	mine := createSchema(t, client, registry, "TenderActivated", definitions["TenderActivated"])
	later, err := client.RegisterSchemaVersion(t.Context(), &glue.RegisterSchemaVersionInput{
		SchemaId:         &gluetypes.SchemaId{RegistryName: aws.String(registry), SchemaName: aws.String("TenderActivated")},
		SchemaDefinition: aws.String(`{"type":"object","title":"a later release"}`),
	})
	require.NoError(t, err)
	require.NotEqual(t, mine, aws.ToString(later.SchemaVersionId))

	got, err := eventbus.NewRegistry(client, time.Minute).SchemaVersionByDefinition(t.Context(), registry, "TenderActivated", definitions["TenderActivated"])

	require.NoError(t, err)
	assert.Equal(t, mine, got.ID, "the version this binary produces, not the registry's latest")
	assert.Equal(t, "AVAILABLE", got.Status)
}

func TestRegistryRefusesATypeThatIsNotRegistered(t *testing.T) {
	client, registry := registryClient(t)
	definitions, err := eventbus.Definitions([]string{"TenderActivated", "TenderHeld"})
	require.NoError(t, err)
	createSchema(t, client, registry, "TenderActivated", definitions["TenderActivated"])

	_, err = eventbus.NewCodec(t.Context(), eventbus.NewRegistry(client, time.Minute), registry, []string{"TenderActivated", "TenderHeld"})

	assert.ErrorContains(t, err, `"TenderHeld"`)
}

func TestRegistryRefusesAVersionRegisteredWithAnotherDefinition(t *testing.T) {
	client, registry := registryClient(t)
	createSchema(t, client, registry, "TenderHeld", `{"type":"object","title":"another definition"}`)

	_, err := eventbus.NewCodec(t.Context(), eventbus.NewRegistry(client, time.Minute), registry, []string{"TenderHeld"})

	assert.ErrorContains(t, err, `"TenderHeld"`)
}
