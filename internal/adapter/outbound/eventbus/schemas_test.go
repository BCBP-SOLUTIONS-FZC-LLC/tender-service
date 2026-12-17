package eventbus

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
)

// schemaGovRegisters is how schema-gov register serialises a schema file (platform-schemagov register.py):
// json.dumps(schema, separators=(",", ":")). The script prints each file's definition under its stem.
const schemaGovRegisters = `
import json, sys
out = {}
for path in sys.argv[1:]:
    with open(path, encoding="utf-8") as f:
        out[path] = json.dumps(json.load(f), separators=(",", ":"))
sys.stdout.write(json.dumps(out))
`

func TestDefinitionsHoldASchemaForEveryProducedEventAndNoOther(t *testing.T) {
	produced, err := apispec.Produced()
	require.NoError(t, err)

	defs, err := Definitions(produced)
	require.NoError(t, err)

	assert.Len(t, defs, len(produced))
	for _, name := range produced {
		assert.NotEmpty(t, defs[name], "%s has a schema file (LLD §6.1)", name)
	}
}

func TestDefinitionsMatchWhatSchemaGovRegistersForEveryProducedEvent(t *testing.T) {
	produced, err := apispec.Produced()
	require.NoError(t, err)
	defs, err := Definitions(produced)
	require.NoError(t, err)
	args := []string{"-I", "-c", schemaGovRegisters}
	byPath := map[string]string{}
	for _, name := range produced {
		p, err := filepath.Abs(filepath.Join("schemas", SchemaStem(name)+".json"))
		require.NoError(t, err)
		args = append(args, p)
		byPath[p] = name
	}

	out, err := exec.Command("python3", args...).Output()
	require.NoError(t, err, "python3 is the interpreter schema-gov runs on")
	var registered map[string]string
	require.NoError(t, json.Unmarshal(out, &registered))

	require.Len(t, registered, len(produced))
	for p, definition := range registered {
		assert.Equal(t, definition, defs[byPath[p]], "%s: the definition looked up is the one registered", byPath[p])
	}
}

func TestDefinitionsFromReportsTheTypeWithoutASchemaFile(t *testing.T) {
	files := fstest.MapFS{"schemas/tender_activated.json": {Data: []byte(`{"a": 1}`)}}

	_, err := definitionsFrom(files, []string{"TenderActivated", "TenderHeld"})

	assert.ErrorContains(t, err, `"TenderHeld"`)
	assert.ErrorContains(t, err, "schemas/tender_held.json")
}

func TestDefinitionsFromRejectsAFileThatIsNotJSON(t *testing.T) {
	files := fstest.MapFS{"schemas/tender_held.json": {Data: []byte(`{"a":`)}}

	_, err := definitionsFrom(files, []string{"TenderHeld"})

	assert.ErrorContains(t, err, `"TenderHeld"`)
}

func TestDefinitionsFromCompactsAndEscapesNonASCIIAsPythonDoes(t *testing.T) {
	files := fstest.MapFS{"schemas/tender_held.json": {Data: []byte("{\n  \"title\": \"caf\u00e9 \U0001F600 \\u00E9\",\n  \"a\": [1, 2]\n}\n")}}

	defs, err := definitionsFrom(files, []string{"TenderHeld"})

	require.NoError(t, err)
	lowerHex := "\\u00" + "e9"
	assert.Equal(t, `{"title":"caf`+lowerHex+` \ud83d\ude00 `+lowerHex+`","a":[1,2]}`, defs["TenderHeld"])
}

func TestCompactAsSchemaGovMatchesPythonForEveryValueKind(t *testing.T) {
	doc := "{\n \"a\": null, \"b\": [true, false, 1, -2.5, [], {}, [[1], {\"k\": \"v\"}]],\n" +
		" \"s\": \"q\\\" b\\\\ n\\n r\\r t\\t bs\\b ff\\f c\\u0001 sl\\/ del\\u007f\"\n}\n"
	path := filepath.Join(t.TempDir(), "doc.json")
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
	out, err := exec.Command("python3", "-I", "-c", schemaGovRegisters, path).Output()
	require.NoError(t, err)
	var registered map[string]string
	require.NoError(t, json.Unmarshal(out, &registered))

	got, err := compactAsSchemaGov([]byte(doc))

	require.NoError(t, err)
	assert.Equal(t, registered[path], got)
}

func TestCompactAsSchemaGovRejectsBrokenJSON(t *testing.T) {
	for name, doc := range map[string]string{"data after the value": `{} {}`, "open array": `[1,`, "open object": `{"a"`, "no value": `{"a":}`, "empty": ``} {
		_, err := compactAsSchemaGov([]byte(doc))
		assert.Error(t, err, name)
	}
}

func TestSchemaStemSnakeCasesTheEventType(t *testing.T) {
	cases := map[string]string{
		"TenderActivated":        "tender_activated",
		"TenantStateChanged":     "tenant_state_changed",
		"DocumentReceived":       "document_received",
		"SSOLinked":              "sso_linked",
		"GenerationGapReported2": "generation_gap_reported2",
	}
	for in, want := range cases {
		assert.Equal(t, want, SchemaStem(in), in)
	}
}
