// Package storage builds the object store, the transit client and the timestamp client for the binaries.
package storage

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/pades"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/timestamp"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/transit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/userprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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

// Sealed reaches the artifact bucket, whose objects are written once under a compliance-mode object lock (§16.15).
func Sealed(ctx context.Context, cfg *config.Config) (*objectstore.Sealed, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Storage.AWSRegion))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = cfg.Process.AppEnv == config.EnvDev })
	return objectstore.NewSealed(client, cfg.Storage.ArtifactBucket, sealedPutTimeout), nil
}

// Packages reaches the artifact bucket as Client Packaging writes archives and converted copies (§7.4.26); each call and
// each part of an upload runs under the part timeout.
func Packages(ctx context.Context, cfg *config.Config) (*objectstore.Packages, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Storage.AWSRegion))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = cfg.Process.AppEnv == config.EnvDev })
	return objectstore.NewPackages(client, cfg.Storage.ArtifactBucket, cfg.Rules.ObjectPartTimeout), nil
}

// sealedPutTimeout is the sealed object put ceiling of the approval's time budget (§7.4.13).
const sealedPutTimeout = 1200 * time.Millisecond

func Transit(cfg *config.Config, m port.Metrics) *transit.Client {
	return transit.New(peer.New("openbao", cfg.Storage.OpenBaoAddr, nil, peer.WithMetrics(m)), transit.Config{
		Mount: cfg.Storage.TransitMount, ErasureKeyTemplate: cfg.Storage.ErasureKeyTemplate, SealingKeyTemplate: cfg.Storage.SealingKeyTemplate,
		ChainPathTemplate: cfg.Storage.SealingChainPathTemplate,
		AuthRole:          cfg.Storage.OpenBaoAuthRole, TokenFile: string(cfg.Storage.OpenBaoTokenFile), Timeout: time.Second,
	}).WithMetrics(m)
}

// Timestamps reaches the timestamp service at TSA_URL and trusts the roots of TSA_TRUST_BUNDLE_FILE (§16.17).
func Timestamps(cfg *config.Config, m port.Metrics) (*timestamp.Client, error) {
	roots, err := trustRoots(cfg)
	if err != nil {
		return nil, err
	}
	return timestamp.New(peer.New("tsa", cfg.Storage.TSAURL, nil, peer.WithMetrics(m)), roots, 2*time.Second), nil
}

func trustRoots(cfg *config.Config) (*x509.CertPool, error) {
	bundle, err := cfg.Storage.TSATrustBundleFile.Read()
	if err != nil {
		return nil, fmt.Errorf("timestamp trust bundle: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(bundle)) {
		return nil, errors.New("timestamp trust bundle holds no certificate")
	}
	return roots, nil
}

// PDFSealer signs approval PDFs with the tenant's sealing key and the timestamp authority's token (§7.4.1 step 5).
func PDFSealer(cfg *config.Config, keys port.SigningKeys) (*pades.Sealer, error) {
	roots, err := trustRoots(cfg)
	if err != nil {
		return nil, err
	}
	return pades.New(keys, cfg.Storage.TSAURL, roots, 2*time.Second), nil
}

// Signatures reads an approver's signature image from the User Profile service (§16.5).
func Signatures(cfg *config.Config, m port.Metrics) *userprofile.Client {
	up := cfg.Peers["USER_PROFILE"]
	return userprofile.New(peer.New("user-profile", up.BaseURL, nil, peer.WithMetrics(m)), peer.New("signature-image", "https://"+cfg.Storage.SignatureHost, nil),
		cfg.Storage.SignatureHost, up.Timeout(""), 800*time.Millisecond)
}
