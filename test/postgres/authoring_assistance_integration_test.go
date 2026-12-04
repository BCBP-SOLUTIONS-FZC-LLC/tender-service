//go:build integration

package postgres_test

import (
	"context"
	"io"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

// draftFrames is the frames of a draft stream that ends in a verdict naming the generation and the cited versions.
func draftFrames(generation string, cited uuid.UUID) string {
	return "event: draft\r\ndata: {\"delta\":\"The scope \"}\r\n\r\nevent: verdict\r\ndata: {\"generation_id\":\"" + generation +
		"\",\"artefact_id\":\"a-7\",\"version_no\":3,\"cited_document_version_ids\":[\"" + cited.String() +
		"\"],\"citations\":[{\"document_version_id\":\"" + cited.String() + "\"},{\"document_version_id\":null}]}\r\n\r\n"
}

func (e *automationEnv) relay(t *testing.T, id identity.Identity, key string, section uuid.UUID, in svcauth.GenerationRequest) (string, error) {
	t.Helper()
	stream, err := e.svc.RequestGeneration(e.ctx, id, key, e.tender, section, in)
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(iotest.OneByteReader(stream))
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	return string(body), nil
}

func TestAssistanceRequestFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	tenant := e.id.TenantID
	cited := uuid.New()
	gid := "g-" + uuid.NewString()
	e.gen.frames = draftFrames(gid, cited)
	f := newArmedFaults(t)
	svc := e.failing(f)

	var stream io.ReadCloser
	failed := sweepInSubtest(t, "draft", f, tenant, func(int) error {
		var err error
		stream, err = svc.RequestGeneration(e.ctx, e.preparator, "k1", e.tender, scope, svcauth.GenerationRequest{Prompt: "Write the scope."})
		return err
	})
	for _, call := range []string{"Tenders.Load", "Reads.Section", "Entitlements.Get", "Engine.OpenSteps", "Generation.Draft"} {
		assert.Contains(t, failed, call)
	}
	body, err := io.ReadAll(iotest.OneByteReader(stream))
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Equal(t, e.gen.frames, string(body), "the frames pass unchanged, line ends included")
	c, err := e.store.Citation(e.ctx, tenant, gid)
	require.NoError(t, err)
	assert.Equal(t, scope, c.SectionID)
	assert.Equal(t, []uuid.UUID{cited, cited}, c.Cited, "the cited versions come from both the id list and the citation list")

	// A regeneration names the artefact of the base generation, found as a citation or as a run.
	fr := newArmedFaults(t)
	fr.spare("Store.RunByGeneration")
	svcR := e.failing(fr)
	base := svcauth.GenerationRequest{Prompt: "Again.", Regenerate: &svcauth.Regenerate{BaseGenerationID: gid, BaseSectionVersion: "v3"}}
	failed = sweepInSubtest(t, "regenerate", fr, tenant, func(int) error {
		var err error
		stream, err = svcR.RequestGeneration(e.ctx, e.preparator, "k2", e.tender, scope, base)
		return err
	})
	assert.Contains(t, failed, "Store.Citation")
	require.NoError(t, stream.Close())

	other := newArmedFaults(t)
	svcO := e.failing(other)
	err = failNamedCallAs(t, other, "Store.RunByGeneration", false, func() error {
		_, err := svcO.RequestGeneration(e.ctx, e.preparator, "k3", e.tender, scope, base)
		return err
	})
	assert.NoError(t, err, "a failed run lookup falls back to the citation of the base generation")

	missing := base
	missing.Regenerate = &svcauth.Regenerate{BaseGenerationID: "unknown"}
	_, err = e.svc.RequestGeneration(e.ctx, e.preparator, "k4", e.tender, scope, missing)
	assert.Equal(t, "GENERATION_NOT_FOUND", codeName(t, err), "a base generation of neither a run nor a draft of the Section")
}

func TestAssistanceRequestRefusals(t *testing.T) {
	e := newAutomationEnv(t, nil)
	scope := e.section(t, "scope")
	tenant := e.id.TenantID
	req := func(key string) error {
		_, err := e.relay(t, e.preparator, key, scope, svcauth.GenerationRequest{Prompt: "Write."})
		return err
	}
	before := tenantRows(t, tenant)

	e.deps.Entitlements = &fixedEntitlements{state: "read_only"}
	e.svc = svcauth.New(e.deps)
	assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, req("k1")), "a read-only tenant starts no generation (§7.3.16 step 3)")
	e.deps.Entitlements = &fixedEntitlements{state: "active"}
	e.svc = svcauth.New(e.deps)

	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET eligibility = 'not_generatable' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, "DELIVERABLE_NOT_GENERATABLE", codeName(t, req("k3")))
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET eligibility = 'generatable' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)

	_, err = admin(t).Exec(context.Background(), `UPDATE section SET state = 'abandoned' WHERE id = $1`, scope)
	require.NoError(t, err)
	assert.Equal(t, "SECTION_STATE_CONFLICT", codeName(t, req("k2")), "an abandoned Section has nothing to draft")

	closeTender(t, e.tender)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, req("k4")))
	after := tenantRows(t, tenant)
	for _, table := range []string{"evidence_log", "outbox_events", "generation_citation"} {
		assert.Equal(t, before[table], after[table], "a refused request writes nothing to %s", table)
	}
}
