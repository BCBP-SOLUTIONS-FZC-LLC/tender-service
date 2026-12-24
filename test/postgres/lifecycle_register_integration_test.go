//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const regRecords = "cluster.local/ns/tender-app/sa/company-records"

// regAPI is the real router at release phase 2 with the register read over the application role's pool.
func regAPI(t *testing.T) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	routes := lifecyclehttp.Routes(lifecyclehttp.Services{
		Register: svclc.NewRegister(postgres.NewTransactor(pool), pglc.NewStore(pool)),
		Callers:  lifecyclehttp.Callers{CompanyRecords: regRecords},
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, RequestDeadline: time.Minute, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: routes,
	})
	require.NoError(t, err)
	return &httpAPI{t: t, router: router}
}

// regGet calls the register read with no x-tenant-id, as the Company Records Service does.
func regGet(a *httpAPI, query string) *apiResponse {
	h := http.Header{}
	h.Set("x-user-id", identity.SystemUser)
	h.Set("x-tenant-roles", identity.SystemUser)
	h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+regRecords)
	return a.send(h, http.MethodGet, "/api/v1/internal/key-destructions?"+query, nil)
}

// regRow writes a register row of the tenant under the retention purge role, as the departure job does.
func regRow(t *testing.T, store *pglc.Store, tenant uuid.UUID, purpose string, approved time.Time) uuid.UUID {
	t.Helper()
	r := lifecycle.KeyDestruction{
		ID: uuid.Must(uuid.NewV7()), TenantID: tenant, Purpose: purpose, KeyName: "key-" + purpose + "-" + tenant.String(),
		Reason: lifecycle.ReasonTenantDeparture, AuthorizedBy: uuid.New(), ApprovedAt: approved, RecordedAt: approved, AuditEvent: uuid.New(),
	}
	ok, err := store.InsertKeyDestruction(context.Background(), r)
	require.NoError(t, err)
	require.True(t, ok)
	return r.ID
}

// regMine reads every page with the limit and keeps the items of the given tenants, in the order served.
func regMine(t *testing.T, a *httpAPI, changedAfter time.Time, limit int, tenants ...uuid.UUID) []map[string]any {
	t.Helper()
	mine := map[string]bool{}
	for _, tn := range tenants {
		mine[tn.String()] = true
	}
	var out []map[string]any
	query := url.Values{"changed_after": {changedAfter.Format(time.RFC3339Nano)}, "limit": {strconv.Itoa(limit)}}
	for range 1000 {
		r := regGet(a, query.Encode()).ok(t, http.StatusOK)
		for _, it := range r.Items(t) {
			if mine[it["tenant_id"].(string)] {
				out = append(out, it)
			}
		}
		next := r.Next(t)
		if next == "" {
			return out
		}
		query.Set("cursor", next)
	}
	t.Fatal("the register read did not reach its last page")
	return nil
}

func TestRegisterReadListsTheRowsApprovedOrDestroyedAfterTheTimeByIdAcrossPages(t *testing.T) {
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	gone, earlier := uuid.New(), uuid.New()
	t.Cleanup(func() {
		_, _ = admin(t).Exec(ctx, `DELETE FROM key_destruction WHERE departed_tenant_id = ANY($1)`, []uuid.UUID{gone, earlier})
	})
	cut := time.Date(2031, 5, 1, 0, 0, 0, 0, time.UTC)
	records := regRow(t, store, gone, lifecycle.KeyPurposeRecords, cut.Add(time.Hour))
	documents := regRow(t, store, gone, lifecycle.KeyPurposeDocuments, cut.Add(time.Hour))
	old := regRow(t, store, earlier, lifecycle.KeyPurposeRecords, cut.Add(-time.Hour))
	regRow(t, store, earlier, lifecycle.KeyPurposeDocuments, cut.Add(-time.Hour))
	edge := uuid.New()
	t.Cleanup(func() { _, _ = admin(t).Exec(ctx, `DELETE FROM key_destruction WHERE departed_tenant_id = $1`, edge) })
	regRow(t, store, edge, lifecycle.KeyPurposeRecords, cut)
	require.NoError(t, store.RecordKeyAttempt(ctx, old, cut.Add(2*time.Hour), lifecycle.KeyResultConfirmed, ""))

	items := regMine(t, regAPI(t), cut, 1, gone, earlier, edge)
	require.Len(t, items, 3, "the rows approved after the time and the row destroyed after it; the ones before and at it are left out")
	ids := []string{items[0]["key_destruction_id"].(string), items[1]["key_destruction_id"].(string), items[2]["key_destruction_id"].(string)}
	assert.ElementsMatch(t, []string{records.String(), documents.String(), old.String()}, ids)
	assert.IsIncreasing(t, ids, "the rows are served by id across pages (§5.2.1.12.8)")
	for _, it := range items {
		if it["key_destruction_id"] == old.String() {
			assert.Equal(t, "destroyed", it["state"])
			assert.NotNil(t, it["destroyed_at"])
			continue
		}
		assert.Equal(t, "authorized", it["state"])
		assert.Nil(t, it["destroyed_at"])
		assert.Equal(t, gone.String(), it["tenant_id"])
	}
	assert.Len(t, items[0], 6, "an item carries no key name, reason or attempts")
}

func TestRegisterReadAsOfIsTheDatabaseClockOfItsTransaction(t *testing.T) {
	db := admin(t)
	var before, after time.Time
	require.NoError(t, db.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&before))
	r := regGet(regAPI(t), "changed_after=2099-01-01T00:00:00Z").ok(t, http.StatusOK)
	require.NoError(t, db.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&after))
	asOf, err := time.Parse(time.RFC3339Nano, r.JSON(t)["as_of"].(string))
	require.NoError(t, err)
	assert.False(t, asOf.Before(before) || asOf.After(after), "as_of %s is not between %s and %s", asOf, before, after)
}

func TestApplicationRoleReadsOnlyTheRegisterColumnsTheReadAnswers(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	read := func(columns string) error {
		return pgcommon.RunInTx(context.Background(), pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT `+columns+` FROM key_destruction LIMIT 1`)
			if err != nil {
				return err
			}
			rows.Close()
			return rows.Err()
		})
	}
	require.NoError(t, read("id, departed_tenant_id, key_purpose, approved_at, destroyed_at"), "the columns the read answers")
	for _, column := range []string{"key_name", "reason", "attempts", "authorized_by_event_id", "audit_event_id"} {
		assert.ErrorContains(t, read(column), "permission denied", "the application role reads no %s (§5.2.1.12.8)", column)
	}
	err := pgcommon.RunInTx(context.Background(), pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE key_destruction SET destroyed_at = now() WHERE id = $1`, uuid.New())
		return err
	})
	assert.ErrorContains(t, err, "permission denied", "the application role never writes the register")
}
