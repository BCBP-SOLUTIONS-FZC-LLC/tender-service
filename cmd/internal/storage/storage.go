// Package storage builds the object store and the transit client for the binaries.
package storage

import (
	"context"
	"fmt"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/transit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

// Objects reaches S3 with the ServiceAccount's role; AWS_ENDPOINT_URL_S3 points it at MinIO locally (§16.15).
func Objects(ctx context.Context, cfg *config.Config) (*objectstore.Store, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Storage.AWSRegion))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = cfg.Process.AppEnv == config.EnvDev })
	return objectstore.New(client, objectstore.Config{
		DocumentBucket: cfg.Storage.DocumentBucket, IntakeBucket: cfg.Storage.IntakeStagingBucket,
		CallTimeout: cfg.Rules.ObjectPartTimeout, CopyTimeout: 30 * time.Second,
	}), nil
}

func Transit(cfg *config.Config) *transit.Client {
	return transit.New(peer.New("transit", cfg.Storage.OpenBaoAddr, nil), transit.Config{
		Mount: cfg.Storage.TransitMount, ErasureKeyTemplate: cfg.Storage.ErasureKeyTemplate, SealingKeyTemplate: cfg.Storage.SealingKeyTemplate,
		ChainPathTemplate: cfg.Storage.SealingChainPathTemplate,
		AuthRole:          cfg.Storage.OpenBaoAuthRole, TokenFile: string(cfg.Storage.OpenBaoTokenFile), Timeout: time.Second,
	})
}
