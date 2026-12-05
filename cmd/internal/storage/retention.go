package storage

import (
	"context"
	"fmt"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

// Retention deletes the objects of a purged Tender from the document bucket and the artifact bucket (§19.2).
func Retention(ctx context.Context, cfg *config.Config) (*objectstore.Retention, error) {
	return retention(ctx, cfg, cfg.Storage.AWSRegion, cfg.Storage.DocumentBucket, cfg.Storage.ArtifactBucket)
}

// ReplicaRetention deletes the same objects from the replica buckets in the replica region. It returns nil when no
// replica is configured.
func ReplicaRetention(ctx context.Context, cfg *config.Config) (*objectstore.Retention, error) {
	st := cfg.Storage
	if st.ReplicaRegion == "" {
		return nil, nil
	}
	return retention(ctx, cfg, st.ReplicaRegion, st.ReplicaDocumentBucket, st.ReplicaArtifactBucket)
}

func retention(ctx context.Context, cfg *config.Config, region, documentBucket, artifactBucket string) (*objectstore.Retention, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = cfg.Process.AppEnv == config.EnvDev })
	return objectstore.NewRetention(client, documentBucket, artifactBucket, cfg.Rules.ObjectPartTimeout), nil
}
