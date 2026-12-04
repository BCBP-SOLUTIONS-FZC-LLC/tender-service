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
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Storage.AWSRegion))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = cfg.Process.AppEnv == config.EnvDev })
	return objectstore.NewRetention(client, cfg.Storage.DocumentBucket, cfg.Storage.ArtifactBucket, cfg.Rules.ObjectPartTimeout), nil
}
