package storage

import (
	"context"
	"fmt"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

// auditTimeout is the ceiling of one read of the artifact bucket by the durability reconciler: a listing page, a head, or
// the bytes of one sealed object that it hashes again.
const auditTimeout = 2 * time.Minute

// SealedAudit reaches the artifact bucket for a job that lists and re-reads sealed objects, so its calls take a longer
// ceiling than the approval's put (§7.4.14).
func SealedAudit(ctx context.Context, cfg *config.Config) (*objectstore.Sealed, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Storage.AWSRegion))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = cfg.Process.IsDev() })
	return objectstore.NewSealed(client, cfg.Storage.ArtifactBucket, objectstore.EveryCall(auditTimeout)), nil
}
