//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func failureService(t *testing.T, grants port.Grants) (*svclc.Failures, *pglc.Store, *postgres.Transactor) {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:note", nil).AnyTimes()
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	a := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store)
	return svclc.NewFailures(a, store, write.NewRunner(tx, pgidem.NewStore()), pgevidence.NewLog(), crypto), store, tx
}

func insertFailure(t *testing.T, tx *postgres.Transactor, store *pglc.Store, tenant uuid.UUID, tender, subject *uuid.UUID, op string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	require.NoError(t, tx.RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
		return store.InsertTerminalFailure(ctx, portlc.TerminalFailure{
			ID: id, TenantID: tenant, TenderID: tender, Operation: op, SubjectID: subject,
			Inputs: map[string]any{"stage_type": "bid_preparation"}, Attempts: 24, ErrorCode: "UNAVAILABLE", At: time.Now(),
		})
	}))
	return id
}

func TestTerminalFailureReplayAndDismiss(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = 'infinity', engine_attempts = 24 WHERE id = $1`, stage)
	require.NoError(t, err)
	svc, store, tx := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	startFailure := insertFailure(t, tx, store, tenant, &tender, &stage, "stage_start")
	otherFailure := insertFailure(t, tx, store, tenant, &tender, nil, "archive_expansion")

	page, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)

	note := "binding fixed"
	got, _, err := svc.Replay(ctx, id, &write.Key{Value: "replay", Fingerprint: "r"}, startFailure, &note)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.ResolutionReplayed, *got.Resolution)
	var attempts int
	var armed bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT engine_attempts, engine_next_attempt_at <= now() FROM stage WHERE id = $1`, stage).Scan(&attempts, &armed))
	assert.Equal(t, 0, attempts)
	assert.True(t, armed, "replay re-arms the parked Stage call (§7.1.30 step 4)")

	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "again", Fingerprint: "a"}, startFailure, nil)
	assert.Equal(t, "TERMINAL_FAILURE_RESOLVED", codeName(t, err))
	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "other", Fingerprint: "o"}, otherFailure, nil)
	assert.Equal(t, "REPLAY_NOT_SUPPORTED", codeName(t, err))

	pool := tenantPool(t, postgres.RoleApp)
	svc.WithExtractions(svclc.NewExtractionTrigger(pglc.NewStore(pool), &fixedEntitlements{state: "active"}, 5*time.Minute))
	extraction := insertFailure(t, tx, store, tenant, &tender, &tender, lifecycle.OpKTIExtraction)
	_, _, err = svc.Replay(ctx, id, &write.Key{Value: "kti", Fingerprint: "k"}, extraction, nil)
	require.NoError(t, err)
	assert.NotNil(t, extractionOf(t, tender).Due, "replaying an extraction failure asks for a new extraction (§7.2.18 step 14)")

	d, _, err := svc.Dismiss(ctx, id, &write.Key{Value: "dismiss", Fingerprint: "d"}, otherFailure, nil)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.ResolutionDismissed, *d.Resolution)

	open, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, open.Items, "open is the default")
	all, err := svc.List(ctx, id, lifecycle.FailureFilter{Limit: 10, IncludeResolved: true})
	require.NoError(t, err)
	assert.Len(t, all.Items, 3)

	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TerminalFailureResolved'`, tender).Scan(&entries))
	assert.Equal(t, 3, entries)
}

func TestTerminalFailureOfARestrictedTenderNeedsAGrant(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	grants := mocks.NewMockGrants(gomock.NewController(t))
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).Return([]access.Grant{{Level: access.LevelNone}}, nil).AnyTimes()
	svc, store, tx := failureService(t, grants)
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	fid := insertFailure(t, tx, store, tenant, &tender, nil, "stage_start")

	page, err := svc.List(asTenant(tenant), id, lifecycle.FailureFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	_, err = svc.Get(asTenant(tenant), id, fid)
	assert.Equal(t, "TERMINAL_FAILURE_NOT_FOUND", codeName(t, err))
}
