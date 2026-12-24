//go:build e2e

package e2e_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/documentscan"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	port "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

// TestTheScanStubAnswersTheScanQueue asks the stub for a scan of a stored object with the service's own client, and
// reads the answer where the worker will take it from (document scan contract §3 to §5). The worker has no handler for
// the queue yet, so the message waits there.
func TestTheScanStubAnswersTheScanQueue(t *testing.T) {
	t.Parallel()
	tenant := uuid.New()
	content := []byte("a plain document of " + tenant.String())
	key := "staging/tenants/" + tenant.String() + "/" + uuid.NewString()
	put, err := e2eSuite.infra.s3.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(e2eDocuments), Key: aws.String(key), Body: bytes.NewReader(content),
	})
	require.NoError(t, err)
	sum := sha256.Sum256(content)
	client := documentscan.New(peer.New(documentscan.Dependency, e2eSuite.scanStub.base, nil), 10*time.Second)
	req := port.ScanRequest{
		RequestID: uuid.New(), TenantID: tenant, Bucket: e2eDocuments, ObjectKey: key,
		ObjectVersionID: aws.ToString(put.VersionId), SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(sum[:]),
	}

	_, err = client.RequestScan(t.Context(), req)
	require.NoError(t, err)

	tn := &e2eTenant{t: t, id: tenant}
	env := tn.onQueue("documentscan-tender-q", "DocumentScanCompleted")
	assert.Equal(t, "document-scan", env["source"])
	assert.Equal(t, req.RequestID.String(), env["subject"])
	assert.Equal(t, "clean", env["data"].(map[string]any)["verdict"])
	report, err := client.ScanStatus(t.Context(), tenant, req.RequestID)
	require.NoError(t, err)
	assert.Equal(t, documents.ScanClean, report.Verdict)
}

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
