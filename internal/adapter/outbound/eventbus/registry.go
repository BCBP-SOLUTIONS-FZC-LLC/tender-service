package eventbus

import (
	"context"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/glue"
	gluetypes "github.com/aws/aws-sdk-go-v2/service/glue/types"
)

// GlueAPI is the one call of the AWS Glue client that the registry lookup makes.
type GlueAPI interface {
	GetSchemaByDefinition(ctx context.Context, in *glue.GetSchemaByDefinitionInput, opts ...func(*glue.Options)) (*glue.GetSchemaByDefinitionOutput, error)
}

// Registry looks a schema version up by its definition (IAM: glue:GetSchemaByDefinition on the registry and its schemas).
type Registry struct {
	api     GlueAPI
	timeout time.Duration
}

var _ events.GlueClient = (*Registry)(nil)

// NewRegistry bounds each lookup by timeout, so a registry that does not answer stops the worker's start (§6.1).
func NewRegistry(api GlueAPI, timeout time.Duration) *Registry {
	return &Registry{api: api, timeout: timeout}
}

func (r *Registry) SchemaVersionByDefinition(ctx context.Context, registryName, schemaName, definition string) (events.GlueSchemaVersion, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	out, err := r.api.GetSchemaByDefinition(ctx, &glue.GetSchemaByDefinitionInput{
		SchemaId:         &gluetypes.SchemaId{RegistryName: &registryName, SchemaName: &schemaName},
		SchemaDefinition: &definition,
	})
	if err != nil {
		return events.GlueSchemaVersion{}, err
	}
	return events.GlueSchemaVersion{ID: aws.ToString(out.SchemaVersionId), Status: string(out.Status)}, nil
}

// NewCodec resolves the registry version of every produced event type once, by the definition this binary holds. A type
// the registry does not hold at that definition fails the call with the type named, because publishing under the wrong
// contract is worse than a worker that does not start (§6.1, §17.1.4).
func NewCodec(ctx context.Context, client events.GlueClient, registryName string, types []string) (*events.GlueCodec, error) {
	defs, err := Definitions(types)
	if err != nil {
		return nil, err
	}
	codec, err := events.NewGlueCodec(ctx, client, events.GlueCodecConfig{Registry: registryName, Schemas: defs})
	if err != nil {
		return nil, fmt.Errorf("schema registry: %w", err)
	}
	return codec, nil
}
