//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// openCrypto seals by encoding, so a test can write a protected object and read it back.
type openCrypto struct{}

func (openCrypto) Encrypt(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
	return "vault:v1:" + base64.StdEncoding.EncodeToString(plain), nil
}

func (openCrypto) Decrypt(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
	out := make([][]byte, len(items))
	for i, it := range items {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(it.Ciphertext, "vault:v1:"))
		if err != nil {
			return nil, err
		}
		out[i] = b
	}
	return out, nil
}

// clashingKeys moves the record version before each of the first clashes writes.
type clashingKeys struct {
	*pgdoc.Store
	t       *testing.T
	clashes int
}

func (c *clashingKeys) WriteKey(ctx context.Context, tenantID, versionID uuid.UUID, rv int64, protected string) (documents.KeyVersion, error) {
	if c.clashes > 0 {
		c.clashes--
		_, err := admin(c.t).Exec(context.Background(), `UPDATE kti_version SET record_version = record_version + 1 WHERE id = $1`, versionID)
		require.NoError(c.t, err)
	}
	return c.Store.WriteKey(ctx, tenantID, versionID, rv, protected)
}

var _ portdoc.KeyStore = (*clashingKeys)(nil)

func insertKey(t *testing.T, tenant, tender uuid.UUID, versionNo int, info documents.KeyInformation) uuid.UUID {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(info)
	require.NoError(t, err)
	sealed, _ := openCrypto{}.Encrypt(context.Background(), tenant, documents.KeyTable, id, b)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, extraction_ref, profile_version, protected)
		VALUES ($1, $2, $3, $4, $5, '7', $6)`, id, tenant, tender, versionNo, id.String(), sealed)
	require.NoError(t, err)
	return id
}

func keyInfo(deadline string) documents.KeyInformation {
	return documents.KeyInformation{EvidenceGrade: "B", Fields: []documents.KeyField{
		{Key: "closing_date", Group: "dates", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "c1", Text: deadline}},
			Interpretation: map[string]any{"value": "2027-01-15T12:00:00Z"}},
		{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{{ID: "b1", Text: "bid bond of 2%"}},
			Interpretation: map[string]any{"value": "2%"}},
		{Key: "site_visit", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeNotApplicable, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}},
		{Key: "insurance", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeNoSupport, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}},
	}}
}

func TestKeyInformationReadsAndChanges(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"}}`))
	require.NoError(t, err)
	store := &clashingKeys{Store: pgdoc.NewStore(pool), t: t}
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		store, fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	tid := e.tender(t)

	_, err = keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{})
	assert.Equal(t, "KEY_INFORMATION_NOT_FOUND", codeName(t, err))
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	insertKey(t, e.id.TenantID, tid, 2, keyInfo("15 Jan 2027, noon"))
	stage := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)

	view, err := keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{Compare: true, Group: documents.ReturnablesGroup})
	require.NoError(t, err)
	assert.Equal(t, 2, view.Version.VersionNo)
	assert.True(t, view.Latest)
	assert.Len(t, view.Info.Fields, 3, "the group filter applies after decryption")
	assert.Equal(t, []string{"closing_date"}, view.Changed, "only the extract that changed")
	one := 1
	view, err = keys.Get(e.ctx, e.id, tid, svcdoc.KeyQuery{VersionNo: &one, FieldKeys: []string{"bid_bond"}})
	require.NoError(t, err)
	assert.False(t, view.Latest)
	assert.Len(t, view.Info.Fields, 1)
	vs, err := keys.Versions(e.ctx, e.id, tid, nil, 10)
	require.NoError(t, err)
	require.Len(t, vs, 2)
	assert.Equal(t, 2, vs[0].VersionNo, "newest first")
	vs, err = keys.Versions(e.ctx, e.id, tid, &vs[0].VersionNo, 10)
	require.NoError(t, err)
	assert.Len(t, vs, 1)

	confirm := svcdoc.KeyChange{VersionNo: 2, Revision: 0, Change: documents.FieldChange{Kind: documents.ChangeConfirm}}
	_, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 1, Change: confirm.Change})
	assert.Equal(t, "KEY_VERSION_SUPERSEDED", codeName(t, err))
	_, err = keys.Change(e.ctx, e.id, tid, "missing", confirm)
	assert.Equal(t, "KEY_FIELD_NOT_FOUND", codeName(t, err))
	note := "checked against the invitation letter"
	confirm.Note = &note
	store.clashes = 1
	f, err := keys.Change(e.ctx, e.id, tid, "bid_bond", confirm)
	require.NoError(t, err, "one record-version clash is read again and applied")
	assert.Equal(t, documents.Verified, f.Verification)
	assert.Equal(t, 1, f.Revision)
	_, err = keys.Change(e.ctx, e.id, tid, "bid_bond", confirm)
	assert.Equal(t, "KEY_FIELD_REVISION_CONFLICT", codeName(t, err))
	store.clashes = 2
	_, err = keys.Change(e.ctx, e.id, tid, "bid_bond", svcdoc.KeyChange{VersionNo: 2, Revision: 1, Change: documents.FieldChange{Kind: documents.ChangeDispute}})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))

	moved := time.Date(2027, 1, 22, 12, 0, 0, 0, time.UTC)
	_, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 2, Change: documents.FieldChange{
		Kind: documents.ChangeCorrect, Interpretation: map[string]any{"value": "next week"}}})
	assert.Equal(t, "KEY_VALUE_INVALID", codeName(t, err), "a date field needs a date")
	f, err = keys.Change(e.ctx, e.id, tid, "closing_date", svcdoc.KeyChange{VersionNo: 2, Change: documents.FieldChange{
		Kind: documents.ChangeCorrect, Interpretation: map[string]any{"value": moved.Format(time.RFC3339)}}})
	require.NoError(t, err)
	assert.Equal(t, 1, f.Revision)
	var deadline, base time.Time
	ctx := context.Background()
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT submission_deadline FROM tender WHERE id = $1`, tid).Scan(&deadline))
	assert.True(t, moved.Equal(deadline), "the corrected deadline is copied onto the Tender")
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT base_date FROM stage WHERE id = $1`, stage).Scan(&base))
	assert.True(t, moved.Equal(base), "and becomes the base date of the live Stages")
	assert.Equal(t, []string{"TenderDeadlineMoved", "TenderDetailsChanged"}, outboxTypes(t, tid.String())[1:])
	assert.Equal(t, []string{documents.EntryKeyVerified, documents.EntryKeyVerified}, entryTypes(t, tid)[1:])
	var texts int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_entry_text WHERE chain_key = $1`, tid).Scan(&texts))
	assert.Equal(t, 1, texts, "the note is kept in the entry text")

	_, items, err := keys.Returnables(e.ctx, e.id, tid)
	require.NoError(t, err)
	require.Len(t, items, 2, "a returnable with no supporting evidence is not required")
	assert.Equal(t, documents.ReturnableOutstanding, items[0].ReturnableStatus())
	assert.Equal(t, documents.ReturnableNotApplicable, items[1].ReturnableStatus())
	f, err = keys.Mark(e.ctx, e.id, tid, "bid_bond", 2, 1, documents.ReturnableSupplied)
	require.NoError(t, err)
	assert.Equal(t, documents.ReturnableSupplied, f.ReturnableStatus())
	_, err = keys.Mark(e.ctx, e.id, tid, "site_visit", 2, 0, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err))
	_, err = keys.Mark(e.ctx, e.id, tid, "closing_date", 2, 1, documents.ReturnableSupplied)
	assert.Equal(t, "RETURNABLE_NOT_FOUND", codeName(t, err))
	assert.Equal(t, documents.EntryReturnableMark, last(entryTypes(t, tid)))

	closeTender(t, tid)
	_, err = keys.Mark(e.ctx, e.id, tid, "bid_bond", 2, 2, documents.ReturnableOutstanding)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestKeyChangeOfARiskBearingFieldAsksForARecompute(t *testing.T) {
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","fact_keys":{"submission_deadline":"closing_date"},
		"compliance":{"risk_rules":{"rule_version":"r1","factors":[{"key":"securities","field_keys":["bid_bond"],"weight":1}]}}}`))
	require.NoError(t, err)
	risk := &commRisk{}
	newKeys := func() *svcdoc.Keys {
		return svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
			pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog()).WithRisk(risk, nopLog{})
	}
	keys := newKeys()
	tid := e.tender(t)
	insertKey(t, e.id.TenantID, tid, 1, keyInfo("15 January"))
	change := func(field string, revision int, kind string) error {
		_, err := keys.Change(e.ctx, e.id, tid, field, svcdoc.KeyChange{VersionNo: 1, Revision: revision, Change: documents.FieldChange{Kind: kind}})
		return err
	}

	require.NoError(t, change("bid_bond", 0, documents.ChangeConfirm))
	assert.Empty(t, risk.calls, "a Tender that is not Assessing computes nothing")
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, tid)
	require.NoError(t, err)
	require.NoError(t, change("closing_date", 0, documents.ChangeConfirm))
	assert.Empty(t, risk.calls, "a field no risk factor names carries no risk")
	require.NoError(t, change("bid_bond", 1, documents.ChangeDispute))
	assert.Equal(t, []uuid.UUID{tid}, risk.calls, "a risk-bearing field of an Assessing Tender asks for a new Risk Profile version (§7.4.20 step 12)")

	risk.err = context.DeadlineExceeded
	require.NoError(t, change("bid_bond", 2, documents.ChangeConfirm), "a failed computation leaves the change in place for the reconciler")
	assert.Len(t, risk.calls, 2)
}
