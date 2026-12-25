package main

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/extraction"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/cmd/internal/storage"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/converter"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

// packagingLease is the run's deadline of 30 minutes (LLD §15.2), so a package a run left is claimed again by the next.
const packagingLease = 30 * time.Minute

// errConverterUnset is a phase 2 deployment that gives the packaging job no converter to call.
var errConverterUnset = errors.New("CONVERTER_BASE_URL is not set")

// packaging assembles the submission packages in assembling (LLD §7.4.26).
func packaging(ctx context.Context, cfg *config.Config, m port.Metrics, log port.Logger) (int, error) {
	if cfg.Rules.ConverterBaseURL == "" {
		return 0, errConverterUnset
	}
	pool, err := sealingLoopPool(ctx, cfg, log)
	if err != nil {
		return 0, err
	}
	defer func() { _ = pool.DrainAndClose(context.Background()) }()
	sealed, err := storage.Sealed(ctx, cfg)
	if err != nil {
		return 0, err
	}
	objects, err := storage.Objects(ctx, cfg)
	if err != nil {
		return 0, err
	}
	pkgObjects, err := storage.Packages(ctx, cfg)
	if err != nil {
		return 0, err
	}
	password, err := cfg.Cache.PasswordFile.Read()
	if err != nil {
		return 0, err
	}
	cache := valkey.New(valkey.Dial(cfg.Cache.Addr, password), cfg.Cache.Timeout)
	crypto, err := storage.Encryption(cfg, m, pglc.NewStore(pool))
	if err != nil {
		return 0, err
	}
	job := svccomm.NewPackagingJob(svccomm.PackagingJobDeps{
		Tx: postgres.NewTransactor(pool), Store: pgcomm.NewPackageStore(pgcomm.NewStore(pool)), Sealed: sealed, Files: objects, Objects: pkgObjects,
		Crypto: crypto, RecordKeys: crypto, Profiles: extraction.Profiles(cfg, cache, m), Evidence: pgevidence.NewLog().WithMetrics(m), Log: log,
		Converter: converter.New(cfg.Rules.ConverterBaseURL, nil, cfg.Rules.PackageConversionMaxBytes, cfg.Rules.PackageConversionTimeout).WithMetrics(m),
		MaxBytes:  cfg.Rules.PackageMaxBytes, Lease: packagingLease, Metrics: m,
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 3},
	})
	n, err := job.RunOnce(ctx)
	log.Info("packaging finished", map[string]any{"cronjob": "packaging", "assembled": n})
	return n, err
}
