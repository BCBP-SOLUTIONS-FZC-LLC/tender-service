// Package storage builds the object store, the erasure key client and the sealing clients for the binaries.
package storage

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"strings"
	"time"

	sealconfig "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/config"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/encryption"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/platformsealing"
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
		DocumentBucket: cfg.Storage.DocumentBucket,
		CallTimeout:    cfg.Rules.ObjectPartTimeout, CopyTimeout: 30 * time.Second,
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

// Transit reaches the key service for the erasure keys. The sealing keys are the platform-sealing library's (Sealing).
// OPENBAO_CA_FILE, when set, is the root the key service's certificate chains to, as for the library.
func Transit(cfg *config.Config, m port.Metrics) *transit.Client {
	var rt http.RoundTripper
	if cfg.Storage.OpenBaoRootCAs != nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = &tls.Config{RootCAs: cfg.Storage.OpenBaoRootCAs, MinVersion: tls.VersionTLS12}
		rt = t
	}
	return transit.New(peer.New("openbao", cfg.Storage.OpenBaoAddr, rt, peer.WithMetrics(m)), transit.Config{
		Mount: cfg.Storage.TransitMount, ErasureKeyTemplate: cfg.Storage.ErasureKeyTemplate,
		AuthRole: cfg.Storage.OpenBaoAuthRole, TokenFile: string(cfg.Storage.OpenBaoTokenFile), Timeout: time.Second,
	}).WithMetrics(m)
}

// Encryption builds the platform-encryption adapter for protected columns and document data keys, with the departure
// store as its write gate (LLD §3.10, §16.16). A setting the library refuses is returned here, so the service stops at
// start-up (LLD §16.16 rule 5).
func Encryption(cfg *config.Config, m port.Metrics, gate encryption.WriteGate) (*encryption.Keys, error) {
	st := cfg.Storage
	keys, err := encryption.New(encryption.Config{
		Addr: st.OpenBaoAddr, CAFile: st.OpenBaoCAFile, Mount: st.TransitMount, ErasureKeyTemplate: st.ErasureKeyTemplate,
		DocumentKeyTemplate: st.DocumentKeyTemplate, AuthRole: st.OpenBaoAuthRole, TokenFile: string(st.OpenBaoTokenFile),
		Timeout: st.EncryptionTimeout, Retries: st.EncryptionRetries,
	}, gate, m)
	if err != nil {
		return nil, fmt.Errorf("platform-encryption: %w", err)
	}
	return keys, nil
}

// defaultAuthRole is the OpenBao role the library logs in with when OPENBAO_AUTH_ROLE is unset, as for the erasure client.
const defaultAuthRole = "tender-service"

// Sealing builds the platform-sealing clients from the library's own variables (LLD §16.16, §16.17). A setting it refuses
// fails here, at start-up. Its warnings, such as a deprecated variable, go to the log.
func Sealing(src config.Source, log port.Logger) (*platformsealing.Set, error) {
	settings, err := sealconfig.FromLookup(func(name string) (string, bool) {
		v, ok := src(name)
		if name == "OPENBAO_AUTH_ROLE" && (!ok || strings.TrimSpace(v) == "") {
			return defaultAuthRole, true
		}
		return v, ok
	})
	if err != nil {
		return nil, fmt.Errorf("sealing configuration: %w", err)
	}
	for _, w := range settings.Warnings {
		log.Warn("sealing configuration", map[string]any{"warning": w})
	}
	return platformsealing.Build(settings, log)
}

// Signatures reads an approver's signature image from the User Profile service (§16.5).
func Signatures(cfg *config.Config, m port.Metrics) *userprofile.Client {
	up := cfg.Peers["USER_PROFILE"]
	return userprofile.New(peer.New("user-profile", up.BaseURL, nil, peer.WithMetrics(m)), peer.New("signature-image", "https://"+cfg.Storage.SignatureHost, nil),
		cfg.Storage.SignatureHost, up.Timeout(""), 800*time.Millisecond)
}
