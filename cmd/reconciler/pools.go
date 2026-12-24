package main

import (
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func loopSpec(cfg *config.Config) postgres.PoolSpec {
	return postgres.PoolSpec{
		Name: "loop", URLFile: cfg.Database.LoopURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleLoop, TenantScoped: true,
		StatementTimeout: cfg.Database.ReconcilerTimeout,
	}
}

// systemSpec is the read role that bypasses row-level security, for a job that reads across tenants and writes
// nothing (LLD §3.2).
func systemSpec(cfg *config.Config) postgres.PoolSpec {
	return postgres.PoolSpec{
		Name: "system", URLFile: cfg.Database.SystemURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RoleSystem,
		StatementTimeout: cfg.Database.ReconcilerTimeout,
	}
}

func purgeSpec(cfg *config.Config) postgres.PoolSpec {
	return postgres.PoolSpec{
		Name: "purge", URLFile: cfg.Database.PurgeURLFile, MaxConns: cfg.Database.MaxConns, Role: postgres.RolePurge,
		StatementTimeout: cfg.Database.ReconcilerTimeout,
	}
}
