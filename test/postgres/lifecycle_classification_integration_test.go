//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const classificationProfile = `{"version":"v3","classification_rules":{"regimes":[{"key":"public","expected_roles":[]},{"key":"private","expected_roles":[]}],
	"structures":["design_build","lump_sum"]}}`

// classifyCalls records the addendum flags and the required-document checks a classification makes.
type classifyCalls struct {
	flags    []string
	required int
}

func (c *classifyCalls) FlagLatest(_ context.Context, _ identity.Identity, _ lifecycle.Tender, reason string) error {
	c.flags = append(c.flags, reason)
	return nil
}

func (c *classifyCalls) PrepareRequiredDocuments(context.Context, uuid.UUID, *string) (profile.RequiredDocumentsInput, error) {
	return profile.RequiredDocumentsInput{}, nil
}

func (c *classifyCalls) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID, profile.RequiredDocumentsInput) error {
	c.required++
	return nil
}

// classifyingTenders is the Tender service with its classification checks wired, over ports f wraps when it is set.
func classifyingTenders(t *testing.T, f *faults, calls *classifyCalls) *svclc.Tenders {
	t.Helper()
	prof, err := profile.Parse([]byte(classificationProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(gomock.NewController(t))
	profiles.EXPECT().Latest(gomock.Any(), gomock.Any()).Return(prof, nil).AnyTimes()
	return tenderServiceWith(t, f).WithClassification(
		wrapped[port.ProfileSource](t, f, "Profiles", mocks.NewMockProfileSource, port.ProfileSource(profiles)),
		wrapped[portlc.AddendumFlagger](t, f, "Flagger", lifecyclemocks.NewMockAddendumFlagger, portlc.AddendumFlagger(calls)),
		wrapped[portauth.RequiredDocuments](t, f, "Required", authoringmocks.NewMockRequiredDocuments, portauth.RequiredDocuments(calls)))
}

func TestClassificationConfirmsOrCorrectsTheRegimeAndStructure(t *testing.T) {
	calls := &classifyCalls{}
	svc, id := classifyingTenders(t, nil, calls), tenderAdmin()
	ctx := asTenant(id.TenantID)
	tender := movedTender(t, svc, id, "assessing")

	_, err := svc.Classify(ctx, id, tender, svclc.Classification{})
	assert.Equal(t, "CLASSIFICATION_EMPTY", codeName(t, err), "a request that names neither axis")
	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("military")})
	assert.Equal(t, "PROFILE_CLASSIFICATION_UNKNOWN", codeName(t, err), "a Regime the profile does not list")
	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Structure: new("barter")})
	assert.Equal(t, "PROFILE_CLASSIFICATION_UNKNOWN", codeName(t, err), "a Structure the profile does not list")
	assert.Empty(t, calls.flags)

	got, err := svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("public"), Structure: new("design_build"), Note: new("Per the ITT.")})
	require.NoError(t, err)
	assert.Equal(t, "public", *got.Regime)
	assert.Equal(t, []string{"regime_or_structure_changed"}, calls.flags, "a first classification after acceptance flags the latest version")
	assert.Equal(t, 1, calls.required, "a new Regime re-runs the required-document check")

	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("public")})
	require.NoError(t, err, "a confirmation changes nothing")
	assert.Equal(t, 1, calls.required)
	assert.Len(t, calls.flags, 1)

	closeTender(t, tender)
	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("private")})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestClassificationReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		svc, id := classifyingTenders(t, f, &classifyCalls{}), tenderAdmin()
		tender := movedTender(t, svc, id, "assessing")
		return failureScenario{writes: tenderWrites(t, tender), run: func() error {
			_, err := svc.Classify(asTenant(id.TenantID), id, tender, svclc.Classification{Regime: new("public"), Structure: new("lump_sum"), Note: new("Per the ITT.")})
			return err
		}}
	}, nil, nil)
}

func lifecycleClassifyPath(tender string) string {
	return "/api/v1/tenders/" + tender + "/classification"
}

// lifecycleClassifiedEntries reads the classification entries of a Tender's chain in order.
func lifecycleClassifiedEntries(t *testing.T, tender string) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload FROM evidence_log WHERE chain_key = $1 AND entry_type = $2 ORDER BY seq`,
		tender, lifecycle.EntryClassified)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var p map[string]any
		require.NoError(t, rows.Scan(&p))
		out = append(out, p)
	}
	require.NoError(t, rows.Err())
	return out
}

func lifecycleTenderRegime(t *testing.T, tender string) *string {
	t.Helper()
	var regime *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT regime FROM tender WHERE id = $1`, tender).Scan(&regime))
	return regime
}

func TestClassificationRoute_CallerWithoutTenderAdminOrBDStanding_Returns403(t *testing.T) {
	e := newLCHTTP(t)
	cases := []struct {
		name  string
		roles []string
	}{
		{name: "a caller with no role in no department", roles: nil},
		{name: "a Tenant Admin without the Tender Admin role and outside the BD department", roles: []string{identity.RoleTenantAdmin}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tender := e.create(t, "Port expansion")
			e.api.do(e.person(tc.roles...), http.MethodPut, lifecycleClassifyPath(tender), map[string]any{"regime": "public"}).
				refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
			assert.Nil(t, lifecycleTenderRegime(t, tender), "the refused call classified nothing")
			assert.Empty(t, lifecycleClassifiedEntries(t, tender))
		})
	}
}

func TestClassificationRoute_RegimeAndNoteAtTheirEdges_AnswersByTheProfileAndTheLimits(t *testing.T) {
	e := newLCHTTP(t)
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{name: "a regime of exactly 100 characters the profile does not list", body: map[string]any{"regime": strings.Repeat("r", 100)},
			status: http.StatusUnprocessableEntity, code: "PROFILE_CLASSIFICATION_UNKNOWN"},
		{name: "a whitespace-only regime", body: map[string]any{"regime": "   "}, status: http.StatusUnprocessableEntity, code: "PROFILE_CLASSIFICATION_UNKNOWN"},
		{name: "a note of exactly 2000 characters", body: map[string]any{"regime": "public", "note": strings.Repeat("n", 2000)}, status: http.StatusOK},
		{name: "a whitespace-only note", body: map[string]any{"regime": "public", "note": "   "}, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tender := e.create(t, "Port expansion")
			got := e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(tender), tc.body)
			if tc.status != http.StatusOK {
				got.refused(t, tc.status, tc.code)
				assert.Nil(t, lifecycleTenderRegime(t, tender))
				return
			}
			assert.Equal(t, "public", got.ok(t, tc.status).JSON(t)["regime"])
			require.Len(t, lifecycleClassifiedEntries(t, tender), 1)
		})
	}
}

func TestClassification_StructureChangedAlone_DoesNotRunTheRequiredDocumentCheck(t *testing.T) {
	calls := &classifyCalls{}
	svc, id := classifyingTenders(t, nil, calls), tenderAdmin()
	ctx := asTenant(id.TenantID)
	tender := movedTender(t, svc, id, "assessing")

	_, err := svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("public")})
	require.NoError(t, err)
	require.Equal(t, 1, calls.required, "the Regime change ran the check once")

	got, err := svc.Classify(ctx, id, tender, svclc.Classification{Structure: new("design_build")})
	require.NoError(t, err)
	assert.Equal(t, "design_build", *got.Structure)
	assert.Equal(t, "public", *got.Regime, "the Regime stays as it was")
	assert.Equal(t, 1, calls.required, "a Structure-only change leaves the check alone")
	assert.Len(t, calls.flags, 2, "the Structure change after Received still flags the latest version")
}

func TestClassificationRoute_SameBodyAndKeyTwice_ExecutesBothTimes(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.create(t, "Port expansion")
	body := map[string]any{"regime": "public"}
	key := uuid.NewString()

	e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(tender), body, "Idempotency-Key", key).ok(t, http.StatusOK)
	e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(tender), body, "Idempotency-Key", key).ok(t, http.StatusOK)

	entries := lifecycleClassifiedEntries(t, tender)
	require.Len(t, entries, 2)
	assert.Equal(t, "correction", entries[0]["kind"])
	assert.Equal(t, "confirmation", entries[1]["kind"], "the second call saw the Regime the first set")
	assert.Equal(t, 2, count(outboxTypes(t, tender), lifecycle.EventClassified))
}

func TestClassificationRoute_RegimeAndStructureWithNote_RecordsOneEntryPerAxisWithTheNoteHashOnTheFirst(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.create(t, "Port expansion")

	e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(tender),
		map[string]any{"regime": "public", "structure": "design_build", "note": "as the invitation says"}).ok(t, http.StatusOK)
	e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(tender), map[string]any{"regime": "private", "structure": "design_build"}).ok(t, http.StatusOK)

	entries := lifecycleClassifiedEntries(t, tender)
	require.Len(t, entries, 4)
	assert.NotEmpty(t, entries[0]["note_sha256"], "the note is hashed on the first entry")
	delete(entries[0], "note_sha256")
	assert.Equal(t, map[string]any{"axis": "regime", "previous": nil, "value": "public", "kind": "correction"}, entries[0])
	assert.Equal(t, map[string]any{"axis": "structure", "previous": nil, "value": "design_build", "kind": "correction"}, entries[1], "the second entry carries no hash")
	assert.Equal(t, map[string]any{"axis": "regime", "previous": "public", "value": "private", "kind": "correction"}, entries[2], "a call with no note hashes nothing")
	assert.Equal(t, map[string]any{"axis": "structure", "previous": "design_build", "value": "design_build", "kind": "confirmation"}, entries[3])

	events := lifecycleEvents(t, tender, "TenderClassified")
	require.Len(t, events, 2, "a call that confirms one axis still publishes")
	assert.Equal(t, "public", events[0]["regime"])
	assert.Equal(t, "private", events[1]["regime"])
	assert.Equal(t, "design_build", events[1]["structure"])
	assert.Equal(t, tender, events[1]["tender_id"])
	var sealed int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM evidence_entry_text WHERE tenant_id = $1`, e.admin.TenantID).Scan(&sealed))
	assert.Equal(t, 1, sealed, "the note is stored encrypted beside its entry")

	one := e.create(t, "Regime only")
	got := e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(one), map[string]any{"regime": "public"}).ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, got["structure"])
	events = lifecycleEvents(t, one, "TenderClassified")
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "structure")
	assert.Nil(t, events[0]["structure"])
}

func TestClassificationRoute_TwoCallsOnOneTender_SerializeOnTheTenderRow(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.create(t, "Port expansion")
	ctx := context.Background()
	holder, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	var holderPID int32
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	_, err = holder.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, tender)
	require.NoError(t, err)

	var wg sync.WaitGroup
	answers := make([]*apiResponse, 2)
	defer func() {
		_ = holder.Rollback(ctx)
		wg.Wait()
	}()
	for i, regime := range []string{"public", "private"} {
		wg.Go(func() {
			answers[i] = e.api.do(e.admin, http.MethodPut, lifecycleClassifyPath(tender), `{"regime":"`+regime+`"}`)
		})
	}
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(ctx, `WITH RECURSIVE waiting(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid))
				UNION
				SELECT a.pid FROM pg_stat_activity a JOIN waiting w ON w.pid = ANY (pg_blocking_pids(a.pid)))
			SELECT count(*) FROM waiting`, holderPID).Scan(&waiting)
		return err == nil && waiting == 2
	}, 30*time.Second, 20*time.Millisecond, "both calls wait for the Tender row lock")
	require.NoError(t, holder.Rollback(ctx))
	wg.Wait()

	for _, a := range answers {
		a.ok(t, http.StatusOK)
	}
	entries := lifecycleClassifiedEntries(t, tender)
	require.Len(t, entries, 2)
	assert.Nil(t, entries[0]["previous"], "the call that took the row first saw no Regime")
	assert.Equal(t, entries[0]["value"], entries[1]["previous"], "the later call saw the earlier value as previous")
	assert.NotEqual(t, entries[0]["value"], entries[1]["value"])
	assert.Equal(t, entries[1]["value"], *lifecycleTenderRegime(t, tender), "the later call's value stands")
}

// lifecycleGapEnv is the classification route over the real stores and the real authoring service, so a Regime change
// raises real gaps. Each authoring port is wrapped by f under the name AuthStore, AuthEvidence or AuthOutbox.
type lifecycleGapEnv struct {
	api    *httpAPI
	id     identity.Identity
	tender string
}

// lifecycleGapStore is the authoring store with a hook that runs once after the open gaps are read.
type lifecycleGapStore struct {
	portauth.Store
	afterGaps func(ctx context.Context)
}

func (s *lifecycleGapStore) Gaps(ctx context.Context, tenantID, tenderID uuid.UUID, f portauth.GapFilter) ([]authoring.Gap, error) {
	gaps, err := s.Store.Gaps(ctx, tenantID, tenderID, f)
	if hook := s.afterGaps; hook != nil && err == nil && len(gaps) > 0 {
		s.afterGaps = nil
		hook(ctx)
	}
	return gaps, err
}

func newLifecycleGapEnv(t *testing.T, f *faults) (*lifecycleGapEnv, *lifecycleGapStore) {
	t.Helper()
	svc, id := tenderServiceWith(t, nil), tenderAdmin()
	prof, err := profile.Parse([]byte(regimeProfile))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	store := pgauth.NewStore(pool)
	gaps := &lifecycleGapStore{Store: wrapped[portauth.Store](t, f, "AuthStore", authoringmocks.NewMockStore, portauth.Store(store))}
	auth := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: gaps, Reads: store, Tenders: svclc.NewGate(svc), Profiles: fixedProfile{prof}, Crypto: openCrypto{},
		Evidence: wrapped[port.EvidenceLog](t, f, "AuthEvidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		Outbox:   wrapped[port.Outbox](t, f, "AuthOutbox", mocks.NewMockOutbox, postgres.NewOutbox()),
	})
	svc.WithClassification(fixedProfile{prof}, nil, auth)
	tender := movedTender(t, svc, id)
	return &lifecycleGapEnv{api: newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc})), id: id, tender: tender.String()}, gaps
}

func TestClassificationRoute_ChangedRegimeGapWriteFails_Returns500AndRollsBackTheClassification(t *testing.T) {
	cases := []struct{ name, target string }{
		{name: "the gap insert", target: "AuthStore.InsertGap#1"},
		{name: "the gap_opened entry", target: "AuthEvidence.Append#1"},
		{name: "the gap.raised enqueue", target: "AuthOutbox.Enqueue#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFaults()
			f.target = tc.target
			e, _ := newLifecycleGapEnv(t, f)
			tender, _ := uuid.Parse(e.tender)
			before := tenderWrites(t, tender)()
			f.armed = true

			got := e.api.do(e.id, http.MethodPut, lifecycleClassifyPath(e.tender), map[string]any{"regime": "public"})

			require.Equal(t, http.StatusInternalServerError, got.Status, "body: %s", got.Body)
			assert.Equal(t, "INTERNAL_ERROR", got.Code())
			assert.NotContains(t, string(got.Body), errInjected.Error())
			require.Contains(t, f.calls, faultCall{id: tc.target, inTx: true}, "the failing call ran inside the transaction")
			assert.Nil(t, lifecycleTenderRegime(t, e.tender), "the classification was rolled back")
			assert.Equal(t, before, tenderWrites(t, tender)(), "no entry and no event survived")
			var gaps int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE tender_id = $1`, e.tender).Scan(&gaps))
			assert.Zero(t, gaps)
		})
	}
}

func TestClassificationRoute_ChangedRegime_RaisesGapsWhoseEventsCarryTheEnvelopeFields(t *testing.T) {
	e, _ := newLifecycleGapEnv(t, nil)

	e.api.do(e.id, http.MethodPut, lifecycleClassifyPath(e.tender), map[string]any{"regime": "public"}).ok(t, http.StatusOK)

	rows, err := admin(t).Query(context.Background(), `SELECT g.id, g.subject_key, o.payload FROM outbox_events o
		JOIN gap g ON g.id = (o.payload::jsonb -> 'data' ->> 'gap_id')::uuid
		WHERE o.ordering_key = $1 AND o.event_type = 'TenderGapRaised' ORDER BY g.subject_key`, e.tender)
	require.NoError(t, err)
	defer rows.Close()
	type raised struct {
		gap     uuid.UUID
		subject string
		payload map[string]any
	}
	var got []raised
	for rows.Next() {
		var r raised
		require.NoError(t, rows.Scan(&r.gap, &r.subject, &r.payload))
		got = append(got, r)
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, 2, "one event per missing role")
	for i, role := range []string{"drawings", "specification"} {
		data, ok := got[i].payload["data"].(map[string]any)
		require.True(t, ok, "payload: %v", got[i].payload)
		assert.Equal(t, role, got[i].subject)
		assert.Equal(t, e.tender, data["tender_id"])
		assert.Equal(t, got[i].gap.String(), data["gap_id"])
		assert.Equal(t, "required_document", data["source"])
		assert.Equal(t, role, data["subject_key"])
		assert.Contains(t, data, "section_id")
		assert.Nil(t, data["section_id"])
		assert.Contains(t, data, "deliverable_id")
		assert.Nil(t, data["deliverable_id"])
		occurred, ok := data["occurred_at"].(string)
		require.True(t, ok, "occurred_at: %v", data["occurred_at"])
		_, err := time.Parse(time.RFC3339Nano, occurred)
		assert.NoError(t, err)
	}
}

// classifyProbe records whether a transaction is open at each call a classification makes to the profile source and the
// encryption service.
type classifyProbe struct {
	mu    sync.Mutex
	calls []faultCall
}

func (p *classifyProbe) note(ctx context.Context, name string) {
	_, inTx := postgres.TxFrom(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, faultCall{id: name, inTx: inTx})
}

type classifyProbeProfiles struct {
	fixedProfile
	probe *classifyProbe
	err   error
}

func (p classifyProbeProfiles) Latest(ctx context.Context, tenantID uuid.UUID) (profile.Profile, error) {
	p.probe.note(ctx, "Profiles.Latest")
	if p.err != nil {
		return profile.Profile{}, p.err
	}
	return p.fixedProfile.Latest(ctx, tenantID)
}

type classifyProbeCrypto struct {
	openCrypto
	probe *classifyProbe
	err   error
}

func (c classifyProbeCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID, plain []byte) (string, error) {
	c.probe.note(ctx, "Crypto.Encrypt")
	if c.err != nil {
		return "", c.err
	}
	return c.openCrypto.Encrypt(ctx, tenantID, table, id, plain)
}

// classifyProbeEnv is the classification route over the real stores and the real authoring service. The Tender service
// reads its own profile as it should, and the authoring service reads its profile and seals its gaps through the probe,
// failing with profileErr and cryptoErr when they are set.
func classifyProbeEnv(t *testing.T, probe *classifyProbe, profileErr, cryptoErr error) (*svclc.Tenders, *lifecycleGapEnv) {
	t.Helper()
	svc, id := tenderServiceWith(t, nil), tenderAdmin()
	prof, err := profile.Parse([]byte(regimeProfile))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	store := pgauth.NewStore(pool)
	auth := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: store, Reads: store, Tenders: svclc.NewGate(svc),
		Profiles: classifyProbeProfiles{fixedProfile: fixedProfile{prof}, probe: probe, err: profileErr},
		Crypto:   classifyProbeCrypto{probe: probe, err: cryptoErr}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
	})
	svc.WithClassification(fixedProfile{prof}, nil, auth)
	tender := movedTender(t, svc, id)
	return svc, &lifecycleGapEnv{api: newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc})), id: id, tender: tender.String()}
}

func TestClassification_RegimeChange_MakesNoProfileOrEncryptionCallInsideItsTransaction(t *testing.T) {
	probe := &classifyProbe{}
	svc, e := classifyProbeEnv(t, probe, nil, nil)
	tender, _ := uuid.Parse(e.tender)

	_, err := svc.Classify(asTenant(e.id.TenantID), e.id, tender, svclc.Classification{Regime: new("public")})
	require.NoError(t, err)

	var gaps int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM gap WHERE tender_id = $1`, tender).Scan(&gaps))
	assert.Equal(t, 2, gaps, "the transaction ran the check and raised one gap for each role the Regime expects")
	probe.mu.Lock()
	defer probe.mu.Unlock()
	encrypts := 0
	for _, c := range probe.calls {
		assert.False(t, c.inTx, "%s ran with a transaction open", c.id)
		if c.id == "Crypto.Encrypt" {
			encrypts++
		}
	}
	assert.Equal(t, 2, encrypts, "one gap description is sealed for each role before the transaction opens")
}

func TestClassificationRoute_ChangedRegimeProfileReadOrGapSealingFails_Answers503AndChangesNothing(t *testing.T) {
	cases := []struct {
		name                  string
		profileErr, cryptoErr error
		code                  string
		sealed                bool
	}{
		{name: "the profile read", profileErr: errcode.New(errcode.ProfileUnresolvable, ""), code: "PROFILE_UNRESOLVABLE"},
		{name: "the sealing of a gap description", cryptoErr: errcode.New(errcode.EncryptionUnavailable, ""), code: "ENCRYPTION_UNAVAILABLE", sealed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := &classifyProbe{}
			_, e := classifyProbeEnv(t, probe, tc.profileErr, tc.cryptoErr)
			tender, _ := uuid.Parse(e.tender)
			before := tenderWrites(t, tender)()

			got := e.api.do(e.id, http.MethodPut, lifecycleClassifyPath(e.tender), map[string]any{"regime": "public"})

			require.Equal(t, http.StatusServiceUnavailable, got.Status, "body: %s", got.Body)
			assert.Equal(t, tc.code, got.Code())
			assert.Nil(t, lifecycleTenderRegime(t, e.tender), "the Regime was not changed")
			assert.Equal(t, before, tenderWrites(t, tender)(), "no entry and no event")
			probe.mu.Lock()
			defer probe.mu.Unlock()
			for _, c := range probe.calls {
				assert.False(t, c.inTx, "%s ran with a transaction open", c.id)
			}
			assert.Equal(t, tc.sealed, slices.ContainsFunc(probe.calls, func(c faultCall) bool { return c.id == "Crypto.Encrypt" }),
				"a failed profile read stops before any description is sealed")
		})
	}
}

func TestClassificationRoute_SatisfiedGapChangedBeforeItCloses_Returns409AndRollsBack(t *testing.T) {
	e, gaps := newLifecycleGapEnv(t, nil)
	tender, _ := uuid.Parse(e.tender)
	e.api.do(e.id, http.MethodPut, lifecycleClassifyPath(e.tender), map[string]any{"regime": "public"}).ok(t, http.StatusOK)
	insertClientDocument(t, e.id.TenantID, tender, "drawings")
	before := tenderWrites(t, tender)()
	gaps.afterGaps = func(ctx context.Context) {
		_, err := admin(t).Exec(ctx, `UPDATE gap SET protected = protected || 'x' WHERE tender_id = $1 AND subject_key = 'drawings'`, e.tender)
		require.NoError(t, err)
	}

	e.api.do(e.id, http.MethodPut, lifecycleClassifyPath(e.tender), map[string]any{"regime": "private"}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

	require.Nil(t, gaps.afterGaps, "the gap changed between the read and the close")
	assert.Equal(t, "public", *lifecycleTenderRegime(t, e.tender), "the classification was rolled back")
	assert.Equal(t, before, tenderWrites(t, tender)())
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM gap WHERE tender_id = $1 AND subject_key = 'drawings'`, e.tender).Scan(&state))
	assert.Equal(t, "open", state)
}
