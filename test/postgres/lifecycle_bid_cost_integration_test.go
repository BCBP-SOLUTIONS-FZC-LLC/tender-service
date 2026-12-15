//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
		SELECT t.tenant_id, t.id, c.category::bid_cost_category, c.amount::numeric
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
	rows, err := admin(t).Query(context.Background(), `SELECT category::text, amount::text FROM bid_cost_item WHERE tender_id = $1 ORDER BY category`, tender)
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
			_, err := tx.Exec(c, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, $3::bid_cost_category, $4::numeric)`,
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
	assert.ErrorContains(t, insert(asTenant(a), a, "travel", "1"), "invalid input value for enum bid_cost_category")
	assert.Equal(t, 1, count(asTenant(a)), "the refused inserts left nothing")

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
			_, err := admin(t).Exec(context.Background(), `DELETE FROM bid_cost_item WHERE tender_id = $1 AND category = $2::bid_cost_category`, tender, c)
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

// The down migration refuses what the previous schema cannot hold, and nothing else (LLD §17.2).
func TestBidCostMigration_DownRefusesDataTheOldSchemaCannotHold_AndRoundTripsOtherwise(t *testing.T) {
	ctx := context.Background()
	db := "bcimig_" + uuid.NewString()[:8] + uuid.NewString()[:8]
	_, err := admin(t).Exec(ctx, "CREATE DATABASE "+db)
	require.NoError(t, err)
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", suite.host, suite.port, db)
	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}))
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	down, err := migrations.FS.ReadFile("000004_bid_cost_categories.down.sql")
	require.NoError(t, err)
	up, err := migrations.FS.ReadFile("000004_bid_cost_categories.up.sql")
	require.NoError(t, err)
	// runDown runs the down migration in a transaction and rolls it back when it is refused.
	runDown := func() error {
		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		if _, err := tx.Exec(ctx, string(down)); err != nil {
			require.NoError(t, tx.Rollback(ctx))
			return err
		}
		return tx.Commit(ctx)
	}
	tenant, tender := uuid.New(), uuid.New()
	_, err = conn.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', '2026-12-01T00:00:00Z')`, tender, tenant)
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

	_, err = conn.Exec(ctx, string(up))
	require.NoError(t, err, "the up migration applies again over the rolled-back schema")
}
