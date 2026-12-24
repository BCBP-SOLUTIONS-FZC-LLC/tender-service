//go:build e2e

package e2e_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPublishedEventsAreFramedWithTheirRegistrySchemaVersion files a Tender and reads the event the relay published:
// its payload carries the 18-byte Glue header of the schema version that dataschema names, and that version is the one
// the registry holds for the type (LLD §6.1, §17.1.3 rule 6).
func TestPublishedEventsAreFramedWithTheirRegistrySchemaVersion(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	created := tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Framed event"}).ok(t, http.StatusCreated).JSON(t)

	env := tn.onTheWire("TenderReceived")

	want := e2eSuite.infra.schemaVersions["TenderReceived"]
	require.NotEmpty(t, want)
	assert.Equal(t, want, env["dataschema"], "dataschema names the registry version of the schema")
	framed, err := base64.StdEncoding.DecodeString(env["data"].(string))
	require.NoError(t, err, "the framed payload travels as a base64 string")
	require.Greater(t, len(framed), 18)
	assert.Equal(t, []byte{0x03, 0x00}, framed[:2], "Glue header version and no compression")
	assert.Equal(t, uuid.MustParse(want), uuid.UUID(framed[2:18]), "the header holds the schema version")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(framed[18:], &payload))
	assert.Equal(t, created["id"], payload["tender_id"])
}
