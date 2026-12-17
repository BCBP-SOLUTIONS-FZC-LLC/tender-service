//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// bciFill gives the Tender the four categories it lacks and a bid cost currency, and sets the amount to the sum. A
// category the Tender already has keeps its amount.
func bciFill(t *testing.T, tender uuid.UUID, currency, staff, consultants, printing, bonds string) {
	t.Helper()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount)
		SELECT t.tenant_id, t.id, c.category, c.amount::numeric
		FROM tender t, (VALUES ('staff_time', $2::text), ('consultants', $3::text), ('printing_courier', $4::text), ('bonds', $5::text)) AS c(category, amount)
		WHERE t.id = $1
		ON CONFLICT (tenant_id, tender_id, category) DO NOTHING`, tender, staff, consultants, printing, bonds)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE tender SET bid_cost_currency = $2,
		bid_cost_amount = (SELECT sum(amount) FROM bid_cost_item WHERE tender_id = $1) WHERE id = $1`, tender, currency)
	require.NoError(t, err)
}

// ocBidCost fills the categories of an outcome test's Tender so that the sum stays the 5000.25 ocPrepare gave it.
func ocBidCost(t *testing.T, e *ocEnv) {
	t.Helper()
	bciFill(t, e.tender, "AED", "4000.25", "1000.00", "0", "0")
}

// bciRows is the Tender's category rows by category.
func bciRows(t *testing.T, tender uuid.UUID) map[string]string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT category, amount::text FROM bid_cost_item WHERE tender_id = $1 ORDER BY category`, tender)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var c, a string
		require.NoError(t, rows.Scan(&c, &a))
		out[c] = a
	}
	require.NoError(t, rows.Err())
	return out
}

// bciTender is the bid cost columns and record version of the Tender.
func bciTender(t *testing.T, tender uuid.UUID) (amount, currency *string, version int64) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT bid_cost_amount::text, bid_cost_currency::text, record_version FROM tender WHERE id = $1`,
		tender).Scan(&amount, &currency, &version))
	return amount, currency, version
}

func bciVersion(t *testing.T, e *lifecycleCreateEnv, id string) any {
	t.Helper()
	return e.api.do(e.admin, http.MethodGet, lifecycleEditPath(id), nil).ok(t, http.StatusOK).JSON(t)["record_version"]
}

// bciPut sends the bid cost with the Tender's current record version.
func bciPut(e *lifecycleCreateEnv, t *testing.T, id string, body map[string]any) *apiResponse {
	t.Helper()
	body["record_version"] = bciVersion(t, e, id)
	return e.api.do(e.admin, http.MethodPut, lifecycleBidCostPath(id), body)
}

// bciFields are the fields a 400 problem names.
func bciFields(t *testing.T, r *apiResponse) []string {
	t.Helper()
	var p struct {
		Errors []struct {
			Field string `json:"field"`
		} `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(r.Body, &p), "body: %s", r.Body)
	var out []string
	for _, f := range p.Errors {
		out = append(out, f.Field)
	}
	return out
}

func TestBidCostRoute_Categories_SetReplaceAndClearKeepTheSum(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	tender := uuid.MustParse(id)
	before := lifecycleEditCount(t, e.admin.TenantID, id)
	step := func(categories map[string]any) map[string]any {
		return bciPut(e, t, id, map[string]any{"currency": "AED", "categories": categories}).ok(t, http.StatusOK).JSON(t)
	}
	assertSum := func(got map[string]any, amount any, rows map[string]string) {
		t.Helper()
		assert.Equal(t, amount, got["bid_cost_amount"])
		stored, _, _ := bciTender(t, tender)
		if amount == nil {
			assert.Nil(t, stored)
		} else {
			require.NotNil(t, stored)
			assert.Equal(t, amount, *stored, "the Tender's amount is the sum of the rows, kept in the same transaction")
		}
		assert.Equal(t, rows, bciRows(t, tender))
		asAny := map[string]any{}
		for k, v := range rows {
			asAny[k] = v
		}
		assert.Equal(t, asAny, got["categories"])
	}

	assertSum(step(map[string]any{"staff_time": "100", "consultants": "50.50"}), "150.50",
		map[string]string{"staff_time": "100.00", "consultants": "50.50"})
	assertSum(step(map[string]any{"staff_time": "200"}), "250.50",
		map[string]string{"staff_time": "200.00", "consultants": "50.50"})
	assertSum(step(map[string]any{"consultants": nil}), "200.00", map[string]string{"staff_time": "200.00"})
	assertSum(step(map[string]any{"bonds": "0"}), "200.00", map[string]string{"staff_time": "200.00", "bonds": "0.00"})
	cleared := step(map[string]any{"staff_time": nil, "bonds": nil})
	assertSum(cleared, nil, map[string]string{})
	assert.Equal(t, "AED", cleared["bid_cost_currency"], "clearing the last category leaves the currency")

	after := lifecycleEditCount(t, e.admin.TenantID, id)
	assert.Equal(t, before.entries+5, after.entries, "each write leaves one TenderUpdated entry")
	var withBidCost int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderUpdated'
		AND payload -> 'fields' @> '["bid_cost"]'`, tender).Scan(&withBidCost))
	assert.Equal(t, 5, withBidCost, "the entry names bid_cost")
}

func TestBidCostRoute_Read_ReturnsTheCategories(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	bciPut(e, t, id, map[string]any{"currency": "USD", "categories": map[string]any{"printing_courier": "12.30"}}).ok(t, http.StatusOK)

	got := e.api.do(e.admin, http.MethodGet, lifecycleEditPath(id), nil).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, map[string]any{"printing_courier": "12.30"}, got["categories"])
	assert.Equal(t, "12.30", got["bid_cost_amount"])
	assert.Equal(t, "USD", got["bid_cost_currency"])
}

func TestBidCostRoute_CategoryWithNoCurrency_Returns400NamingTheCurrencyAndWritesNothing(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	tender := uuid.MustParse(id)

	r := bciPut(e, t, id, map[string]any{"categories": map[string]any{"staff_time": "10"}})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"currency"}, bciFields(t, r))
	assert.Empty(t, bciRows(t, tender))

	bciPut(e, t, id, map[string]any{"currency": "AED", "categories": map[string]any{"staff_time": "10"}}).ok(t, http.StatusOK)
	_, _, version := bciTender(t, tender)

	// The request names no category, but one is still set, so the cleared currency is refused after the rows are read.
	r = bciPut(e, t, id, map[string]any{"hours": "1"})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"currency"}, bciFields(t, r))
	assert.Equal(t, map[string]string{"staff_time": "10.00"}, bciRows(t, tender))
	amount, currency, after := bciTender(t, tender)
	assert.Equal(t, "10.00", *amount)
	assert.Equal(t, "AED", *currency)
	assert.Equal(t, version, after, "the refused write changed nothing")
}

func TestBidCostRoute_StaleRecordVersion_Returns409AndWritesNoCategory(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	tender := uuid.MustParse(id)

	e.api.do(e.admin, http.MethodPut, lifecycleBidCostPath(id), map[string]any{
		"record_version": 999, "currency": "AED", "categories": map[string]any{"staff_time": "10"}}).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

	assert.Empty(t, bciRows(t, tender), "the category rows are written in the transaction that the conflict rolls back")
	amount, currency, _ := bciTender(t, tender)
	assert.Nil(t, amount)
	assert.Nil(t, currency)
}

func TestBidCostItemTable_IsTenantScopedAndRefusesWhatTheTenderRowWouldNot(t *testing.T) {
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleApp)
	a, b, tender := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(a), pool, tender, a))
	insert := func(c context.Context, tenant uuid.UUID, category, amount string) error {
		return pgcommon.RunInTx(c, pool, pgx.TxOptions{}, func(c context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(c, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, $3, $4::numeric)`,
				tenant, tender, category, amount)
			return err
		})
	}
	count := func(c context.Context) int {
		var n int
		require.NoError(t, pgcommon.RunInTx(c, pool, pgx.TxOptions{}, func(c context.Context, tx pgx.Tx) error {
			return tx.QueryRow(c, `SELECT count(*) FROM bid_cost_item WHERE tender_id = $1`, tender).Scan(&n)
		}))
		return n
	}
	require.NoError(t, insert(asTenant(a), a, "staff_time", "10"))

	assert.Equal(t, 1, count(asTenant(a)))
	assert.Equal(t, 0, count(asTenant(b)), "another tenant sees no row")
	assert.Equal(t, 0, count(ctx), "a use with no identity sees no row")
	assert.ErrorContains(t, insert(asTenant(b), a, "consultants", "1"), `new row violates row-level security policy for table "bid_cost_item"`)
	assert.ErrorContains(t, insert(asTenant(a), a, "staff_time", "2"), "duplicate key", "one row for a category of a Tender")
	assert.ErrorContains(t, insert(asTenant(a), a, "bonds", "-0.01"), "bid_cost_item_amount_check", "an amount below zero")
	assert.NoError(t, insert(asTenant(a), a, "travel_costs", "1"), "a key of the tenant's own is a row of its own; the service checks it against the lists")
	assert.ErrorContains(t, insert(asTenant(a), a, "Travel", "1"), "bid_cost_item_category_check", "a key outside the key form")
	assert.ErrorContains(t, insert(asTenant(a), a, "1travel", "1"), "bid_cost_item_category_check", "a key that starts with a digit")
	assert.Equal(t, 2, count(asTenant(a)), "the refused inserts left nothing")

	_, err := admin(t).Exec(ctx, `DELETE FROM tender WHERE id = $1`, tender)
	assert.ErrorContains(t, err, "bid_cost_item_tender_id_fkey", "a Tender with category rows is not deleted behind the purge")
}

func TestTenderBidCostCurrencyRule_AnAmountNeedsACurrencyButACurrencyNeedsNoAmount(t *testing.T) {
	ctx := context.Background()
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))

	_, err := admin(t).Exec(ctx, `UPDATE tender SET bid_cost_currency = 'AED' WHERE id = $1`, tender)
	assert.NoError(t, err, "a currency is held before the first category")
	_, err = admin(t).Exec(ctx, `UPDATE tender SET bid_cost_currency = NULL, bid_cost_amount = 1 WHERE id = $1`, tender)
	assert.ErrorContains(t, err, "tender_bid_cost_currency_check", "an amount with no currency")

	var oldRule int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'tender'::regclass AND contype = 'c'
		AND pg_get_constraintdef(oid) LIKE '%(bid_cost_amount IS NULL) = (bid_cost_currency IS NULL)%'`).Scan(&oldRule))
	assert.Zero(t, oldRule, "the both-or-neither rule is gone")
}

// The refusal at a move to Won or Lost (LLD §7.6.12 rule 8). Each case misses one thing the move needs; the refusal
// leaves the Tender, the response and the outcome record as they were, and the same request succeeds once it is filled.
func TestBidCostRequired_MoveToWonOrLost_IsRefusedWhileACategoryOrTheCurrencyIsMissing(t *testing.T) {
	moves := []struct {
		name   string
		states []string
		in     svcseal.ResponseInput
		to     string
	}{
		{"a favourable award", []string{"active", "submitted"}, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true),
			AwardKind: new("letter_of_award"), AwardedOn: new("2026-12-03"), ContractValue: new("2500000.50"), Currency: new("AED")}, "won"},
		{"an unfavourable award", []string{"active", "submitted"}, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(false),
			AwardedOn: new("2026-12-03"), ReasonCategory: new("price")}, "lost"},
		{"a failed qualification", nil, svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: new(false),
			ReasonCategory: new("experience")}, "lost"},
	}
	type gap struct {
		name  string
		apply func(t *testing.T, tender uuid.UUID)
	}
	gaps := []gap{
		{"no category is set", func(*testing.T, uuid.UUID) {}},
		{"no currency", func(t *testing.T, tender uuid.UUID) {
			bciFill(t, tender, "AED", "1", "2", "3", "4")
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET bid_cost_currency = NULL, bid_cost_amount = NULL WHERE id = $1`, tender)
			require.NoError(t, err)
		}},
	}
	for _, c := range []string{"staff_time", "consultants", "printing_courier", "bonds"} {
		gaps = append(gaps, gap{"no " + c, func(t *testing.T, tender uuid.UUID) {
			bciFill(t, tender, "AED", "1", "2", "3", "4")
			_, err := admin(t).Exec(context.Background(), `DELETE FROM bid_cost_item WHERE tender_id = $1 AND category = $2`, tender, c)
			require.NoError(t, err)
		}})
	}
	for _, m := range moves {
		for _, g := range gaps {
			t.Run(m.name+" with "+g.name, func(t *testing.T) {
				e := newOcEnv(t, m.states...)
				svc := ocResponses(t, e)
				g.apply(t, e.tender)
				from := tenderState(t, e.tender)
				in := m.in
				in.ReceivedAt = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

				_, _, err := svc.Record(e.ctx, e.id, ocKey(), e.tender, in)

				require.Error(t, err)
				assert.Equal(t, "BID_COST_REQUIRED", codeName(t, err))
				assert.Equal(t, from, tenderState(t, e.tender), "the Tender does not move")
				assert.Zero(t, fxCount(t, `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender), "the response is not kept")
				_, recorded := ocRead(t, e.tender)
				assert.False(t, recorded, "no outcome record")

				bciFill(t, e.tender, "AED", "1", "2", "3", "4")
				_, _, err = svc.Record(e.ctx, e.id, ocKey(), e.tender, in)
				require.NoError(t, err, "the same response is accepted once the bid cost is filled")
				assert.Equal(t, m.to, tenderState(t, e.tender))
			})
		}
	}
}

func TestBidCostRequired_CategoriesOfZero_CountAsFilledAndTheOutcomeCopiesTheCurrency(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	svc := ocResponses(t, e)
	bciFill(t, e.tender, "USD", "0", "0", "0", "0")

	ocWon(t, e, svc, "AED")

	assert.Equal(t, "won", tenderState(t, e.tender))
	var amount, bidCurrency, currency string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT bid_cost_amount::text, bid_cost_currency::text, currency::text FROM tender_outcome
		WHERE tender_id = $1`, e.tender).Scan(&amount, &bidCurrency, &currency))
	assert.Equal(t, "0.00", amount)
	assert.Equal(t, "USD", bidCurrency, "the bid cost currency is copied with the amount")
	assert.Equal(t, "AED", currency, "and is kept apart from the award's currency")
}

func TestBidCostRequired_LostOutcome_CopiesTheBidCostCurrency(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	svc := ocResponses(t, e)
	bciFill(t, e.tender, "EUR", "5000.25", "0", "0", "0")

	e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(false), AwardedOn: new("2026-12-03"), ReasonCategory: new("price")})

	row := ocMustRead(t, e.tender)
	assert.Equal(t, "lost", row.FinalState)
	assert.Equal(t, "5000.25", *row.Amount)
	var bidCurrency string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT bid_cost_currency::text FROM tender_outcome WHERE tender_id = $1`, e.tender).Scan(&bidCurrency))
	assert.Equal(t, "EUR", bidCurrency)
}

// A withdrawal, a rejection, a decline, a lapse and a contract are not refused: their tests in
// commercial_outcomes_integration_test.go run on a Tender with no category rows. The cases here are the other
// responses that move nothing or only a Stage.
func TestBidCostRequired_ResponsesThatMoveNoTender_AreNotRefused(t *testing.T) {
	t.Run("a conditional award", func(t *testing.T) {
		e := newOcEnv(t, "active", "submitted")
		svc := ocResponses(t, e).WithConditions(condRegister(t))

		e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("conditional_award"),
			AwardedOn: new("2026-12-03"), ContractValue: new("10.00"), Currency: new("AED"), Text: sealing.ResponseText{Notes: new("subject to a bond")}})

		assert.Equal(t, "submitted", tenderState(t, e.tender))
	})
	t.Run("a qualification that passed", func(t *testing.T) {
		e := newOcEnv(t)
		svc := ocResponses(t, e)

		e.record(t, svc, svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: new(true)})

		assert.Equal(t, "assessing", tenderState(t, e.tender))
	})
	t.Run("a counterparty withdrawal copies the currency the Tender holds", func(t *testing.T) {
		e := newOcEnv(t, "active")

		_, _, err := e.tenders.CounterpartyWithdrawal(e.ctx, e.id, ocKey(), e.tender, svclc.Withdrawal{Party: "Client", Reason: "budget cut",
			ReasonCategory: new("client_budget")})

		require.NoError(t, err)
		var bidCurrency string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT bid_cost_currency::text FROM tender_outcome WHERE tender_id = $1`, e.tender).Scan(&bidCurrency))
		assert.Equal(t, "AED", bidCurrency)
	})
}

// bciMigrated is a database of its own at the latest schema, with the helpers to run a migration file in a
// transaction that is rolled back when the file is refused.
func bciMigrated(t *testing.T) (*pgx.Conn, func(file string) error) {
	t.Helper()
	ctx := context.Background()
	db := "bcimig_" + uuid.NewString()[:8] + uuid.NewString()[:8]
	_, err := admin(t).Exec(ctx, "CREATE DATABASE "+db)
	require.NoError(t, err)
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", suite.host, suite.port, db)
	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}))
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn, func(file string) error {
		sql, err := migrations.FS.ReadFile(file)
		require.NoError(t, err)
		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			require.NoError(t, tx.Rollback(ctx))
			return err
		}
		return tx.Commit(ctx)
	}
}

// The down migration of the key change refuses what the enum cannot hold, and nothing else (LLD §17.2).
func TestBidCostKeyMigration_DownRefusesCategoriesTheEnumCannotHold_AndRoundTripsOtherwise(t *testing.T) {
	ctx := context.Background()
	conn, run := bciMigrated(t)
	tenant, tender := uuid.New(), uuid.New()
	_, err := conn.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', '2026-12-01T00:00:00Z')`, tender, tenant)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, 'staff_time', 10), ($1, $2, 'legal', 5)`, tenant, tender)
	require.NoError(t, err)

	assert.ErrorContains(t, run("000008_bid_cost_category_keys.down.sql"), "bid_cost_item holds a category the previous schema has no place for")
	_, err = conn.Exec(ctx, `UPDATE bid_cost_item SET category = 'materials' WHERE category = 'legal'`)
	require.NoError(t, err)
	assert.ErrorContains(t, run("000008_bid_cost_category_keys.down.sql"), "bid_cost_item holds a category", "a standard key outside the four is refused too")
	_, err = conn.Exec(ctx, `DELETE FROM bid_cost_item WHERE category = 'materials'`)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, bid_cost_categories) VALUES ($1, '[{"key":"legal","label":"Legal","active":true}]')`, tenant)
	require.NoError(t, err)
	assert.ErrorContains(t, run("000008_bid_cost_category_keys.down.sql"), "a tenant holds bid cost categories of its own")
	var stillText bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT data_type = 'text' FROM information_schema.columns WHERE table_name = 'bid_cost_item' AND column_name = 'category'`).Scan(&stillText))
	assert.True(t, stillText, "a refused rollback changes nothing")

	_, err = conn.Exec(ctx, `UPDATE tenant_settings SET bid_cost_categories = '[]' WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	require.NoError(t, run("000008_bid_cost_category_keys.down.sql"))
	var enum, column int
	require.NoError(t, conn.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_type WHERE typname = 'bid_cost_category'),
		(SELECT count(*) FROM pg_attribute WHERE attrelid = 'tenant_settings'::regclass AND attname = 'bid_cost_categories' AND NOT attisdropped)`).Scan(&enum, &column))
	assert.Equal(t, 1, enum, "the enum is back")
	assert.Zero(t, column, "the settings column is gone")
	var kept string
	require.NoError(t, conn.QueryRow(ctx, `SELECT category::text FROM bid_cost_item WHERE tender_id = $1`, tender).Scan(&kept))
	assert.Equal(t, "staff_time", kept, "a row the enum holds survives the rollback")
	_, err = conn.Exec(ctx, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, 'materials', 1)`, tenant, tender)
	assert.ErrorContains(t, err, "invalid input value for enum bid_cost_category", "the previous schema refuses a key outside the four")

	require.NoError(t, run("000008_bid_cost_category_keys.up.sql"), "the up migration applies again over the rolled-back schema")
	_, err = conn.Exec(ctx, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, 'legal', 1)`, tenant, tender)
	assert.NoError(t, err)
	var categories string
	require.NoError(t, conn.QueryRow(ctx, `SELECT bid_cost_categories::text FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&categories))
	assert.Equal(t, "[]", categories, "a settings row of the earlier schema reads an empty list")
}

// The down migration of the category table refuses what the previous schema cannot hold, and nothing else (LLD §17.2).
func TestBidCostMigration_DownRefusesDataTheOldSchemaCannotHold_AndRoundTripsOtherwise(t *testing.T) {
	ctx := context.Background()
	conn, run := bciMigrated(t)
	require.NoError(t, run("000008_bid_cost_category_keys.down.sql"), "the later migration is reversed first")
	runDown := func() error { return run("000004_bid_cost_categories.down.sql") }
	tenant, tender := uuid.New(), uuid.New()
	_, err := conn.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', '2026-12-01T00:00:00Z')`, tender, tenant)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, 'staff_time', 10)`, tenant, tender)
	require.NoError(t, err)

	assert.ErrorContains(t, runDown(), "bid_cost_item holds categories", "a category row stops the rollback")
	_, err = conn.Exec(ctx, `DELETE FROM bid_cost_item`)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `UPDATE tender SET bid_cost_currency = 'AED' WHERE id = $1`, tender)
	require.NoError(t, err)
	assert.ErrorContains(t, runDown(), "a Tender holds a bid cost currency with no amount", "the old schema refuses a currency with no amount")
	var stillThere bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT to_regclass('bid_cost_item') IS NOT NULL`).Scan(&stillThere))
	assert.True(t, stillThere, "a refused rollback changes nothing")

	_, err = conn.Exec(ctx, `UPDATE tender SET bid_cost_currency = NULL WHERE id = $1`, tender)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on, bid_cost_amount, bid_cost_currency)
		VALUES ($1, $2, $3, 1, 'lost', '2026-12-01', 10, 'AED')`, uuid.New(), tenant, tender)
	require.NoError(t, err)
	assert.ErrorContains(t, runDown(), "an outcome record holds a bid cost currency", "the rollback would lose an outcome's bid cost currency")
	_, err = conn.Exec(ctx, `DELETE FROM tender_outcome WHERE tender_id = $1`, tender)
	require.NoError(t, err)
	require.NoError(t, runDown())
	var table, column, enum, rule int
	require.NoError(t, conn.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_class WHERE relname = 'bid_cost_item'),
		(SELECT count(*) FROM pg_attribute WHERE attrelid = 'tender_outcome'::regclass AND attname = 'bid_cost_currency' AND NOT attisdropped),
		(SELECT count(*) FROM pg_type WHERE typname = 'bid_cost_category'),
		(SELECT count(*) FROM pg_constraint WHERE conrelid = 'tender'::regclass AND contype = 'c'
		   AND pg_get_constraintdef(oid) LIKE '%(bid_cost_amount IS NULL) = (bid_cost_currency IS NULL)%')`).Scan(&table, &column, &enum, &rule))
	assert.Zero(t, table)
	assert.Zero(t, column)
	assert.Zero(t, enum)
	assert.Equal(t, 1, rule, "the both-or-neither rule is back")

	require.NoError(t, run("000004_bid_cost_categories.up.sql"), "the up migration applies again over the rolled-back schema")
	require.NoError(t, run("000008_bid_cost_category_keys.up.sql"), "and so does the key change after it")
}

// bciTenantSettings sets the tenant's own categories directly, creating the settings row when the tenant has none.
func bciTenantSettings(t *testing.T, tenant uuid.UUID, categories string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, bid_cost_categories) VALUES ($1, $2::jsonb)
		ON CONFLICT (tenant_id) DO UPDATE SET bid_cost_categories = EXCLUDED.bid_cost_categories`, tenant, categories)
	require.NoError(t, err)
}

const bciLegalAndOld = `[{"key":"legal","label":"Legal","active":true},{"key":"old","label":"Old","active":false}]`

// offered is the keys of the categories a Tender detail lists.
func bciOffered(t *testing.T, detail map[string]any) []map[string]any {
	t.Helper()
	list, ok := detail["bid_cost_categories"].([]any)
	require.True(t, ok, "the detail carries bid_cost_categories: %v", detail)
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		out = append(out, c.(map[string]any))
	}
	return out
}

func TestBidCostRoute_TenantCategories_AreCheckedListedAndRenamedAcrossEveryTender(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	tender := uuid.MustParse(id)
	bciTenantSettings(t, e.admin.TenantID, bciLegalAndOld)
	put := func(categories map[string]any) *apiResponse {
		return bciPut(e, t, id, map[string]any{"currency": "AED", "categories": categories})
	}

	r := put(map[string]any{"travel": "1"})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories.travel"}, bciFields(t, r), "an unknown key")
	r = put(map[string]any{"old": "1"})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories.old"}, bciFields(t, r), "an amount for a retired category the Tender holds nothing in")
	r = put(map[string]any{"old": nil})
	r.ok(t, http.StatusOK)
	assert.Empty(t, bciRows(t, tender), "nothing was written by the refusals")

	got := put(map[string]any{"legal": "7.50", "materials": "2", "bonds": "0"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, map[string]any{"legal": "7.50", "materials": "2.00", "bonds": "0.00"}, got["categories"])
	assert.Equal(t, "9.50", got["bid_cost_amount"])
	offered := bciOffered(t, got)
	require.Len(t, offered, 8, "the seven standard categories and the tenant's active one; the retired one is held by no amount")
	assert.Equal(t, map[string]any{"key": "bonds", "label": nil, "standard": true, "required": true, "active": true}, offered[3])
	assert.Equal(t, map[string]any{"key": "materials", "label": nil, "standard": true, "required": false, "active": true}, offered[4])
	assert.Equal(t, map[string]any{"key": "legal", "label": "Legal", "standard": false, "required": false, "active": true}, offered[7])

	// The tenant retires a category the Tender holds an amount in: it stays listed, inactive, and its amount can change or clear.
	bciTenantSettings(t, e.admin.TenantID, `[{"key":"legal","label":"Law","active":false},{"key":"old","label":"Old","active":false}]`)
	got = e.api.do(e.admin, http.MethodGet, lifecycleEditPath(id), nil).ok(t, http.StatusOK).JSON(t)
	offered = bciOffered(t, got)
	require.Len(t, offered, 8)
	assert.Equal(t, map[string]any{"key": "legal", "label": "Law", "standard": false, "required": false, "active": false}, offered[7],
		"a renamed and retired category the Tender holds shows its new label")
	got = put(map[string]any{"legal": "8"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "8.00", got["categories"].(map[string]any)["legal"])
	got = put(map[string]any{"legal": nil}).ok(t, http.StatusOK).JSON(t)
	assert.Len(t, bciOffered(t, got), 7, "once cleared, the retired category is not offered")
	r = put(map[string]any{"legal": "1"})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories.legal"}, bciFields(t, r), "and an amount for it is refused again")
}

func TestBidCostRoute_TenantCategories_OfAnotherTenantAreUnknown(t *testing.T) {
	a, b := newLifecycleCreateEnv(t), newLifecycleCreateEnv(t)
	idB, _ := lifecycleFileTender(t, b)
	bciTenantSettings(t, a.admin.TenantID, bciLegalAndOld)

	r := bciPut(b, t, idB, map[string]any{"currency": "AED", "categories": map[string]any{"legal": "1"}})

	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories.legal"}, bciFields(t, r), "tenant A's key is no category of tenant B")
	got := b.api.do(b.admin, http.MethodGet, lifecycleEditPath(idB), nil).ok(t, http.StatusOK).JSON(t)
	assert.Len(t, bciOffered(t, got), 7, "and tenant B's detail lists only the standard ones")
}

func TestBidCostRoute_TwentySevenCategoriesOfTheLargestAmount_FitTheColumn(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	var list []map[string]any
	categories := map[string]any{}
	for _, c := range []string{"staff_time", "consultants", "printing_courier", "bonds", "materials", "equipment", "other"} {
		categories[c] = "99999999999999.99"
	}
	for i := range 20 {
		key := fmt.Sprintf("tenant_%02d", i)
		list = append(list, map[string]any{"key": key, "label": "Label " + key, "active": true})
		categories[key] = "99999999999999.99"
	}
	listJSON, err := json.Marshal(list)
	require.NoError(t, err)
	bciTenantSettings(t, e.admin.TenantID, string(listJSON))

	got := bciPut(e, t, id, map[string]any{"currency": "AED", "categories": categories}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "2699999999999999.73", got["bid_cost_amount"], "27 times the largest amount")
	assert.Len(t, got["categories"], 27)
	r := bciPut(e, t, id, map[string]any{"currency": "AED", "categories": map[string]any{"staff_time": "100000000000000"}})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories.staff_time"}, bciFields(t, r), "fifteen integer digits")
	categories["extra_key"] = "1"
	r = bciPut(e, t, id, map[string]any{"currency": "AED", "categories": categories})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories"}, bciFields(t, r), "a 28th key")
}

// A tenant that retires a category waits for a bid cost write that read the list, and the write after it sees the
// retirement. The settings write is held open on a second connection, so the interleaving is driven, not hoped for
// (LLD §7.1.2 step 6).
func TestBidCostRoute_SettingsWriteRacingABidCostWrite_TheBidCostWaitsAndSeesTheRetirement(t *testing.T) {
	ctx := context.Background()
	e := newLifecycleCreateEnv(t)
	id, _ := lifecycleFileTender(t, e)
	tender := uuid.MustParse(id)
	bciTenantSettings(t, e.admin.TenantID, bciLegalAndOld)
	version := bciVersion(t, e, id)

	settings, err := pgx.Connect(ctx, admin(t).Config().ConnString())
	require.NoError(t, err)
	defer func() { _ = settings.Close(ctx) }()
	tx, err := settings.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE tenant_settings SET bid_cost_categories = '[{"key":"legal","label":"Legal","active":false},{"key":"old","label":"Old","active":false}]'
		WHERE tenant_id = $1`, e.admin.TenantID)
	require.NoError(t, err)

	var wg sync.WaitGroup
	answer := make(chan *apiResponse, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		answer <- e.api.do(e.admin, http.MethodPut, lifecycleBidCostPath(id), map[string]any{
			"record_version": version, "currency": "AED", "categories": map[string]any{"legal": "5"}})
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock'
			AND query ILIKE '%FROM tenant_settings%FOR SHARE%')`).Scan(&waiting))
		return waiting
	}, 30*time.Second, 20*time.Millisecond, "the bid cost write waits for the settings row")
	select {
	case r := <-answer:
		t.Fatalf("the bid cost write answered %d while the settings write was open", r.Status)
	default:
	}
	require.NoError(t, tx.Commit(ctx))
	wg.Wait()

	r := <-answer
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, []string{"categories.legal"}, bciFields(t, r), "the write read the list after the retirement")
	assert.Empty(t, bciRows(t, tender))
}

func TestBidCostRequired_OptionalAndTenantRowsNeverMakeUpForARequiredCategory(t *testing.T) {
	e := newOcEnv(t, "active", "submitted")
	svc := ocResponses(t, e)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount)
		SELECT t.tenant_id, t.id, c, 0 FROM tender t, unnest(ARRAY['staff_time', 'consultants', 'printing_courier', 'materials', 'equipment', 'other', 'legal']) AS c
		WHERE t.id = $1`, e.tender)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET bid_cost_currency = 'AED', bid_cost_amount = 0 WHERE id = $1`, e.tender)
	require.NoError(t, err)
	in := svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(false), AwardedOn: new("2026-12-03"), ReasonCategory: new("price"),
		ReceivedAt: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}

	_, _, err = svc.Record(e.ctx, e.id, ocKey(), e.tender, in)

	require.Error(t, err, "seven rows are no substitute for bonds")
	assert.Equal(t, "BID_COST_REQUIRED", codeName(t, err))

	_, err = admin(t).Exec(context.Background(), `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount)
		SELECT tenant_id, id, 'bonds', 0 FROM tender WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, _, err = svc.Record(e.ctx, e.id, ocKey(), e.tender, in)
	require.NoError(t, err, "the four required ones are enough, with zero as filled, beside optional and tenant rows")
	assert.Equal(t, "lost", tenderState(t, e.tender))
}
