package lifecycle

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// ebStore is an object store that keeps multipart uploads in memory.
type ebStore struct {
	mu      sync.Mutex
	parts   map[string]map[int32][]byte
	done    map[string][]byte
	ids     int
	docs    map[string][]byte
	failPut bool
}

func (s *ebStore) start(_ context.Context, key string, _ map[string]string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids++
	id := key + "#" + string(rune('a'+s.ids))
	s.parts[id] = map[int32][]byte{}
	return id, nil
}

func (s *ebStore) put(_ context.Context, _, id string, n int32, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPut {
		return errors.New("object store down")
	}
	s.parts[id][n] = append([]byte{}, body...)
	return nil
}

func (s *ebStore) complete(_ context.Context, key, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []byte
	for n := int32(1); n <= int32(len(s.parts[id])); n++ {
		all = append(all, s.parts[id][n]...)
	}
	s.done[key] = all
	return "v1", nil
}

type ebRig struct {
	b      *ExportBuilder
	store  *ebStore
	tenant uuid.UUID
	export uuid.UUID
	key    []byte
	text   string
}

func newEBRig(t *testing.T, partSize int64) *ebRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &ebRig{
		store: &ebStore{parts: map[string]map[int32][]byte{}, done: map[string][]byte{}, docs: map[string][]byte{}}, tenant: uuid.New(), export: uuid.New(),
		key: bytes.Repeat([]byte{7}, 32), text: "the reason for the decision",
	}
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.start).AnyTimes()
	objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.put).AnyTimes()
	objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.complete).AnyTimes()
	docKey := bytes.Repeat([]byte{9}, 32)
	docSealed, err := envelope.SealAll(docKey, []byte("document bytes"))
	require.NoError(t, err)
	objects.EXPECT().Get(gomock.Any(), "doc-object", "ver1").Return(io.NopCloser(bytes.NewReader(docSealed)), nil).AnyTimes()

	keys := mocks.NewMockKeyService(ctrl)
	keys.EXPECT().DataKey(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.export).Return(r.key, "wrapped-export-key", 1, nil).AnyTimes()
	docRow := uuid.New()
	keys.EXPECT().UnwrapDataKey(gomock.Any(), r.tenant, lifecycle.DocumentTable, docRow, "wrapped-doc").Return(docKey, nil).AnyTimes()
	sealedKey := bytes.Repeat([]byte{5}, 32)
	artifact := uuid.New()
	keys.EXPECT().UnwrapDataKey(gomock.Any(), r.tenant, lifecycle.SealedArtifact, artifact, "wrapped-art").Return(sealedKey, nil).AnyTimes()
	artSealed, err := envelope.SealAll(sealedKey, []byte("signed pdf"))
	require.NoError(t, err)
	sealed := mocks.NewMockSealedObjects(ctrl)
	sealed.EXPECT().GetSealed(gomock.Any(), "art-object").Return(artSealed, map[string]string{"wrapped-data-key": "wrapped-art"}, nil).AnyTimes()

	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
		out := make([][]byte, len(items))
		for i, it := range items {
			out[i] = []byte(strings.TrimPrefix(it.Ciphertext, "enc:"))
		}
		return out, nil
	}).AnyTimes()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	signing := mocks.NewMockSigningKeys(ctrl)
	signing.EXPECT().LatestVersion(gomock.Any(), r.tenant).Return(2, nil).AnyTimes()
	signing.EXPECT().PublicKey(gomock.Any(), r.tenant, gomock.Any()).Return(&priv.PublicKey, nil).AnyTimes()
	signing.EXPECT().Chain(gomock.Any(), r.tenant, gomock.Any()).Return([]*x509.Certificate{}, nil).AnyTimes()
	signing.EXPECT().Sign(gomock.Any(), r.tenant, 0, gomock.Any()).Return([]byte("signature"), 2, nil).AnyTimes()
	stamps := mocks.NewMockTimestamps(ctrl)
	stamps.EXPECT().Stamp(gomock.Any(), []byte("signature")).Return([]byte("token"), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), nil).AnyTimes()

	head, entry1, entry2 := uuid.New(), uuid.New(), uuid.New()
	text := "enc:" + `"` + r.text + `"`
	reader := lifecyclemocks.NewMockExportReader(ctrl)
	reader.EXPECT().ChainHeads(gomock.Any(), r.tenant).Return([]portlc.ExportChainHead{{ChainKey: head, LastSeq: 2, LastHash: "h2"}}, nil).AnyTimes()
	reader.EXPECT().EvidencePage(gomock.Any(), r.tenant, head, int64(0), gomock.Any()).Return([]portlc.ExportEntry{
		{ID: entry1, Seq: 1, EntryType: "A", Payload: []byte(`{"a":1}`), Hash: "h1", TextProtected: &text},
		{ID: entry2, Seq: 2, EntryType: "B", Payload: []byte(`{}`), Hash: "h2", PrevHash: "h1"},
	}, nil).AnyTimes()
	reader.EXPECT().ChecksPage(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]portlc.ExportCheck{{ID: uuid.New(), Kind: "tenant"}}, nil).AnyTimes()
	reader.EXPECT().RowsPage(gomock.Any(), gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).DoAndReturn(
		func(_ context.Context, table string, _, _ uuid.UUID, _ int) ([]portlc.ExportRow, error) {
			if table == "tender" {
				return []portlc.ExportRow{{ID: uuid.New(), Body: []byte(`{"title":"T"}`), Protected: `enc:{"notes":"n"}`}}, nil
			}
			return nil, nil
		}).AnyTimes()
	reader.EXPECT().DocumentsPage(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]portlc.ExportDocument{
		{ID: uuid.New(), ObjectKey: "doc-object", ObjectVersionID: "ver1", WrappedDataKey: "wrapped-doc", KeyRowID: docRow, SizeBytes: 14},
	}, nil).AnyTimes()
	reader.EXPECT().SealedPage(gomock.Any(), lifecycle.SealedArtifact, r.tenant, uuid.Nil, gomock.Any()).Return([]portlc.ExportSealed{{ID: artifact, ObjectKey: "art-object"}}, nil).AnyTimes()
	reader.EXPECT().SealedPage(gomock.Any(), lifecycle.SealedSubmission, r.tenant, uuid.Nil, gomock.Any()).Return(nil, nil).AnyTimes()

	r.b = NewExportBuilder(ExportBuilderDeps{
		Reader: reader, Objects: objects, Sealed: sealed, Keys: keys, Crypto: crypto, Signing: signing, Stamps: stamps, PartSize: partSize,
		Now: func() time.Time { return time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC) },
	})
	return r
}

// object reads an export object back the way the download route does: header, wrapped key, sealed body.
func (r *ebRig) object(t *testing.T, name string) []byte {
	t.Helper()
	raw, ok := r.store.done[lifecycle.ExportObjectKey(r.tenant, name)]
	require.True(t, ok, "object %s was written", name)
	n := binary.BigEndian.Uint32(raw)
	assert.Equal(t, "wrapped-export-key", string(raw[4:4+n]))
	plain, err := io.ReadAll(envelope.NewDecryptReader(r.key, bytes.NewReader(raw[4+n:])))
	require.NoError(t, err)
	return plain
}

func unzipAll(t *testing.T, b []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		require.NoError(t, err)
		out[f.Name], err = io.ReadAll(rc)
		require.NoError(t, err)
		_ = rc.Close()
	}
	return out
}

func TestExportBuilderWritesEncryptedPartsAManifestAndItsSeal(t *testing.T) {
	r := newEBRig(t, 0)
	parts, manifestSHA, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.NoError(t, err)

	require.Len(t, parts, 3, "one data part, the manifest and its seal")
	assert.Equal(t, []string{"part-0001.zip", lifecycle.ManifestName, lifecycle.ManifestSealName}, []string{parts[0].PartName, parts[1].PartName, parts[2].PartName})
	for _, p := range parts {
		plain := r.object(t, p.PartName)
		sum := sha256.Sum256(plain)
		assert.Equal(t, hex.EncodeToString(sum[:]), p.SHA256, p.PartName)
		assert.Equal(t, int64(len(plain)), p.SizeBytes, p.PartName)
	}

	files := unzipAll(t, r.object(t, "part-0001.zip"))
	var evidenceFile string
	for name, body := range files {
		if strings.HasPrefix(name, "evidence/") && strings.Contains(string(body), r.text) {
			evidenceFile = name
		}
	}
	assert.NotEmpty(t, evidenceFile, "an entry's decrypted text is in the export")
	assert.Equal(t, "document bytes", string(files[findPrefix(t, files, "documents/")]))
	assert.Equal(t, "signed pdf", string(files[findPrefix(t, files, "artifacts/")]))
	assert.Contains(t, string(files["records/tender-0001.ndjson"]), `"notes":"n"`, "a protected column is decrypted")
	assert.Contains(t, string(files["keys/v2-public.pem"]), "PUBLIC KEY")
	assert.Contains(t, files, "keys/v1-chain.pem")
	assert.Contains(t, string(files["evidence/chain_heads.json"]), "h2")

	var m manifest
	manifestBody := r.object(t, lifecycle.ManifestName)
	require.NoError(t, json.Unmarshal(manifestBody, &m))
	sum := sha256.Sum256(manifestBody)
	assert.Equal(t, hex.EncodeToString(sum[:]), manifestSHA)
	assert.Equal(t, r.export, m.ExportID)
	for _, f := range m.Files {
		body, ok := files[f.Path]
		require.True(t, ok, f.Path)
		fs := sha256.Sum256(body)
		assert.Equal(t, hex.EncodeToString(fs[:]), f.SHA256, f.Path)
		assert.Equal(t, "part-0001.zip", f.Part)
	}
	assert.Len(t, m.Files, len(files), "the manifest lists every file")

	var seal manifestSeal
	require.NoError(t, json.Unmarshal(r.object(t, lifecycle.ManifestSealName), &seal))
	assert.Equal(t, manifestSHA, seal.ManifestSHA256)
	assert.Equal(t, 2, seal.KeyVersion)
	assert.NotEmpty(t, seal.TimestampToken)
}

func findPrefix(t *testing.T, files map[string][]byte, prefix string) string {
	t.Helper()
	for name := range files {
		if strings.HasPrefix(name, prefix) {
			return name
		}
	}
	require.Failf(t, "missing file", "no file under %s", prefix)
	return ""
}

func TestExportBuilderStartsANewPartWhenTheNextFileWouldNotFit(t *testing.T) {
	r := newEBRig(t, 4<<20+10)
	parts, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.NoError(t, err)
	assert.Greater(t, len(parts), 3, "a part too small for every file leaves some for the next part")
	var m manifest
	require.NoError(t, json.Unmarshal(r.object(t, lifecycle.ManifestName), &m))
	seen := map[string]bool{}
	for _, f := range m.Files {
		seen[f.Part] = true
		files := unzipAll(t, r.object(t, f.Part))
		assert.Contains(t, files, f.Path, "each file is in the part the manifest names")
	}
	assert.Greater(t, len(seen), 1)
}

func TestExportBuilderSealsAnObjectOfExactlyOnePartSizeWithoutATrailingEmptyPart(t *testing.T) {
	r := newEBRig(t, 0)
	sink, err := r.b.newSink(context.Background(), r.tenant, r.export, "part-0009.zip")
	require.NoError(t, err)
	plain := bytes.Repeat([]byte{1}, envelope.PartSize)
	_, err = sink.Write(plain)
	require.NoError(t, err)
	part, err := sink.close()
	require.NoError(t, err)
	assert.Equal(t, int64(envelope.PartSize), part.SizeBytes)
	assert.Equal(t, plain, r.object(t, "part-0009.zip"))
	assert.Len(t, r.store.parts, 1)
	for _, p := range r.store.parts {
		assert.Len(t, p, 1, "one stored part and no empty one after it")
	}
}

func TestExportBuilderWritesAnEmptyObjectAsOneEmptyPart(t *testing.T) {
	r := newEBRig(t, 0)
	sink, err := r.b.newSink(context.Background(), r.tenant, r.export, "part-0008.zip")
	require.NoError(t, err)
	part, err := sink.close()
	require.NoError(t, err)
	assert.Zero(t, part.SizeBytes)
	assert.Empty(t, r.object(t, "part-0008.zip"))
}

func TestExportBuilderStopsOnAFailedUpload(t *testing.T) {
	r := newEBRig(t, 0)
	r.store.failPut = true
	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upload export part")
}

func TestExportBuilderLeavesAnErasedTextOut(t *testing.T) {
	r := newEBRig(t, 0)
	erased := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	enc := "enc:\"x\""
	w := &exportWriter{b: r.b, ctx: context.Background(), tenant: r.tenant, export: r.export}
	got, err := w.entryTexts([]portlc.ExportEntry{
		{ID: uuid.New(), TextProtected: &enc, TextErasedAt: &erased},
		{ID: uuid.New(), TextProtected: ptr(lifecycle.Redacted)},
		{ID: uuid.New()},
	})
	require.NoError(t, err)
	assert.Empty(t, got)

	tomb := `enc:{"erased_at":"2027-01-01T00:00:00Z","erasure_request_id":"` + uuid.NewString() + `"}`
	id := uuid.New()
	got, err = w.entryTexts([]portlc.ExportEntry{{ID: id, TextProtected: &tomb}})
	require.NoError(t, err)
	assert.Empty(t, got, "a tombstone is an erased text")
}
