package lifecycle

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	libkeys "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// ebStore is an object store that keeps multipart uploads in memory.
type ebStore struct {
	mu      sync.Mutex
	parts   map[string]map[int32][]byte
	done    map[string][]byte
	ids     int
	docs    map[string][]byte
	failPut bool
	// failPutOn fails a part of the upload whose key ends with it; failComplete fails every completion.
	failPutOn    string
	failComplete bool
	failAbort    bool
	// onPut runs inside a part upload, before it answers.
	onPut func()
	keys  map[string]string
	// aborted holds the upload ids that were aborted, and abortCtxErr the error of each abort's context.
	aborted     []string
	abortCtxErr []error
}

func (s *ebStore) start(_ context.Context, key string, _ map[string]string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids++
	id := key + "#" + string(rune('a'+s.ids))
	s.parts[id] = map[int32][]byte{}
	s.keys[id] = key
	return id, nil
}

func (s *ebStore) abort(ctx context.Context, _, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aborted = append(s.aborted, id)
	s.abortCtxErr = append(s.abortCtxErr, ctx.Err())
	delete(s.parts, id)
	if s.failAbort {
		return errors.New("abort refused")
	}
	return nil
}

// open lists the uploads that were started and neither completed nor aborted.
func (s *ebStore) open() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, key := range s.keys {
		if _, done := s.done[key]; !done && !slices.Contains(s.aborted, id) {
			out = append(out, id)
		}
	}
	return out
}

func (s *ebStore) put(_ context.Context, _, id string, n int32, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onPut != nil {
		s.onPut()
	}
	if s.failPut || (s.failPutOn != "" && strings.HasSuffix(s.keys[id], s.failPutOn)) {
		return errors.New("object store down")
	}
	s.parts[id][n] = append([]byte{}, body...)
	return nil
}

func (s *ebStore) complete(_ context.Context, key, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failComplete {
		return "", errors.New("object store down")
	}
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
	// src issues a new data key for each export object: one key seals one content per part number (LLD §7.2.19).
	src  *datakey.Source
	text string
	// docSealed is the document's sealed object, and artWrapped the wrapped key its signed artifact is sealed under.
	docSealed  []byte
	artWrapped string
}

func newEBRig(t *testing.T, partSize int64) *ebRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &ebRig{
		store: &ebStore{parts: map[string]map[int32][]byte{}, done: map[string][]byte{}, docs: map[string][]byte{}, keys: map[string]string{}}, tenant: uuid.New(), export: uuid.New(),
		src: datakey.NewSource(t), text: "the reason for the decision",
	}
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.start).AnyTimes()
	objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.put).AnyTimes()
	objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.complete).AnyTimes()
	objects.EXPECT().AbortUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.store.abort).AnyTimes()
	docRow := uuid.New()
	docKey := r.src.Key(docRow)
	var err error
	r.docSealed, err = envelope.SealAll(docKey, []byte("document bytes"))
	require.NoError(t, err)
	wrappedDoc := string(docKey.Wrapped())
	objects.EXPECT().Get(gomock.Any(), "doc-object", "ver1").Return(io.NopCloser(bytes.NewReader(r.docSealed)), nil).AnyTimes()

	// The export's own objects take keys under the erasure key only: the key service has no DataKey call to answer.
	records := mocks.NewMockRecordKeys(ctrl)
	records.EXPECT().RecordsDataKey(gomock.Any(), r.tenant, lifecycle.DepartureTable, r.export).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID) (*libenv.DataKey, error) {
			return r.src.Key(r.export), nil
		}).AnyTimes()
	keys := mocks.NewMockKeyService(ctrl)
	fileRow := uuid.New()
	fileKey := r.src.Key(fileRow)
	fileSealed, err := envelope.SealAll(fileKey, []byte("deliverable bytes"))
	require.NoError(t, err)
	wrappedFile := string(fileKey.Wrapped())
	objects.EXPECT().Get(gomock.Any(), "file-object", "fv1").DoAndReturn(func(context.Context, string, string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(fileSealed)), nil
	}).AnyTimes()
	keys.EXPECT().UnwrapDataKey(gomock.Any(), r.tenant, "content_version", fileRow, wrappedFile).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
			return r.src.Unwrap(fileRow, fileKey.Wrapped()), nil
		}).AnyTimes()
	// Each unwrap gives a key of its own, which the builder closes.
	keys.EXPECT().UnwrapDataKey(gomock.Any(), r.tenant, lifecycle.DocumentTable, docRow, wrappedDoc).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
			return r.src.Unwrap(docRow, docKey.Wrapped()), nil
		}).AnyTimes()
	artifact := uuid.New()
	sealedKey := r.src.Key(artifact)
	r.artWrapped = string(sealedKey.Wrapped())
	records.EXPECT().UnwrapRecordsDataKey(gomock.Any(), r.tenant, lifecycle.SealedArtifact, artifact, r.artWrapped).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
			return r.src.Unwrap(artifact, sealedKey.Wrapped()), nil
		}).AnyTimes()
	artSealed, err := envelope.SealAll(sealedKey, []byte("signed pdf"))
	require.NoError(t, err)
	sealed := mocks.NewMockSealedObjects(ctrl)
	sealed.EXPECT().GetSealed(gomock.Any(), "art-object").Return(artSealed, map[string]string{"wrapped-data-key": r.artWrapped}, nil).AnyTimes()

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
	// A file that is not clean has no object the rig answers for, as the sweep removes a blocked one.
	reader.EXPECT().DocumentsPage(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]portlc.ExportDocument{
		{ID: uuid.New(), ObjectKey: "doc-object", ObjectVersionID: "ver1", WrappedDataKey: wrappedDoc, KeyRowID: docRow, SizeBytes: 14,
			ContentHash: hashOfDocumentBytes, ScanState: "clean"},
		{ID: ebBlockedDocument, ObjectKey: "swept-object", WrappedDataKey: "w", ScanState: "infected"},
		{ID: ebPendingDocument, ObjectKey: "not-yet-object", ScanState: "pending"},
		{ID: ebPlainDocument, ObjectKey: "not-yet-encrypted", ScanState: "clean"},
	}, nil).AnyTimes()
	reader.EXPECT().FilesPage(gomock.Any(), r.tenant, uuid.Nil, gomock.Any()).Return([]portlc.ExportDocument{
		{ID: uuid.New(), ObjectKey: "file-object", ObjectVersionID: "fv1", WrappedDataKey: wrappedFile, KeyRowID: fileRow, SizeBytes: 17,
			ContentHash: hashOfDeliverableBytes, ScanState: "clean"},
		{ID: ebBlockedFile, ObjectKey: "swept-file", WrappedDataKey: "w", ScanState: "unscannable"},
	}, nil).AnyTimes()
	reader.EXPECT().SealedPage(gomock.Any(), lifecycle.SealedArtifact, r.tenant, uuid.Nil, gomock.Any()).Return([]portlc.ExportSealed{
		{ID: artifact, ObjectKey: "art-object", SealedHash: sealedPDFHash},
		{ID: ebBlockedArtifact, ObjectKey: "art-of-a-blocked-file", SealedHash: sealedPDFHash, FileState: "infected"},
	}, nil).AnyTimes()
	reader.EXPECT().SealedPage(gomock.Any(), lifecycle.SealedSubmission, r.tenant, uuid.Nil, gomock.Any()).Return(nil, nil).AnyTimes()

	r.b = NewExportBuilder(ExportBuilderDeps{
		Reader: reader, Objects: objects, Sealed: sealed, Keys: keys, RecordKeys: records, Crypto: crypto, Signing: signing, Stamps: stamps, PartSize: partSize,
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
	key := r.src.Unwrap(r.export, libkeys.WrappedKey(raw[4:4+n]))
	plain, err := io.ReadAll(envelope.NewDecryptReader(key, envelope.PlainSize(int64(len(raw[4+n:]))), bytes.NewReader(raw[4+n:])))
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
	require.NotEmpty(t, r.store.done)
	for key := range r.store.done {
		assert.True(t, strings.HasPrefix(key, "tenants/"+r.tenant.String()+"/export/"), "%s lies under the tenant's export", key)
	}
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

var (
	ebBlockedDocument = uuid.New()
	ebPendingDocument = uuid.New()
	ebPlainDocument   = uuid.New()
	ebBlockedFile     = uuid.New()
	ebBlockedArtifact = uuid.New()

	hashOfDeliverableBytes = func() string { s := sha256.Sum256([]byte("deliverable bytes")); return hex.EncodeToString(s[:]) }()
)

// §19.6 export step 2.
func TestExportBuilderCarriesCleanDeliverableFilesAndListsWhatItLeavesOut(t *testing.T) {
	r := newEBRig(t, 0)
	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.NoError(t, err, "a blocked file whose object is gone does not fail the export")

	files := unzipAll(t, r.object(t, "part-0001.zip"))
	assert.Equal(t, "deliverable bytes", string(files[findPrefix(t, files, "deliverable_files/")]))
	var m manifest
	require.NoError(t, json.Unmarshal(r.object(t, lifecycle.ManifestName), &m))
	assert.ElementsMatch(t, []manifestLeftOut{
		{Path: "documents/" + ebBlockedDocument.String(), Reason: "scan_infected"},
		{Path: "documents/" + ebPendingDocument.String(), Reason: "scan_pending"},
		{Path: "documents/" + ebPlainDocument.String(), Reason: "not_encrypted"},
		{Path: "deliverable_files/" + ebBlockedFile.String(), Reason: "scan_unscannable"},
		{Path: "artifacts/" + ebBlockedArtifact.String(), Reason: "scan_infected"},
	}, m.LeftOut)
	for _, out := range m.LeftOut {
		assert.NotContains(t, files, out.Path)
	}
}

// §19.6 export step 6: the manifest names the tenant's files, so its stored bytes are not readable.
func TestExportBuilderStoresTheManifestAndItsSealEncrypted(t *testing.T) {
	r := newEBRig(t, 0)
	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.NoError(t, err)

	for _, name := range []string{lifecycle.ManifestName, lifecycle.ManifestSealName} {
		stored := r.store.done[lifecycle.ExportObjectKey(r.tenant, name)]
		require.NotEmpty(t, stored, name)
		assert.NotContains(t, string(stored), "manifest_sha256", name)
		assert.NotContains(t, string(stored), r.export.String(), name)
		assert.NotContains(t, string(stored), "evidence/", name)
	}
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
	assert.Empty(t, r.store.open(), "the upload that failed is aborted, so the bucket keeps no incomplete upload")
	assert.Len(t, r.store.aborted, 1)
}

func TestExportBuilderAbortsEveryUploadItLeavesOpen(t *testing.T) {
	r := newEBRig(t, 0)
	r.store.failComplete = true
	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.ErrorContains(t, err, "complete export upload")
	assert.Empty(t, r.store.open(), "a completion that fails leaves no incomplete upload")
	assert.Len(t, r.store.aborted, 1)

	r = newEBRig(t, 0)
	r.store.failPutOn = lifecycle.ManifestName
	_, _, err = r.b.Build(context.Background(), r.tenant, r.export)
	require.ErrorContains(t, err, "upload export part")
	assert.Empty(t, r.store.open(), "the manifest's upload is aborted")
	require.Len(t, r.store.aborted, 1, "the data part that completed stays")
	assert.Contains(t, r.store.aborted[0], lifecycle.ManifestName)
	assert.Contains(t, r.store.done, lifecycle.ExportObjectKey(r.tenant, "part-0001.zip"))
}

func TestExportBuilderAbortsAfterItsContextEnded(t *testing.T) {
	r := newEBRig(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.store.failPut = true
	r.store.onPut = cancel
	_, _, err := r.b.Build(ctx, r.tenant, r.export)
	require.Error(t, err)
	require.Len(t, r.store.aborted, 1)
	assert.NoError(t, r.store.abortCtxErr[0], "the abort runs on a context that the cancelled build did not end")
}

func TestExportBuilderReportsTheBuildErrorWhenTheAbortFails(t *testing.T) {
	r := newEBRig(t, 0)
	r.store.failPut, r.store.failAbort = true, true
	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.ErrorContains(t, err, "upload export part")
	assert.NotContains(t, err.Error(), "abort refused")
	assert.Len(t, r.store.aborted, 1, "the abort was tried")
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

// ebfFault fails the call of a dependency that carries the target number, counted across every dependency of a build.
type ebfFault struct{ calls, target int }

var errEbfInjected = errors.New("injected failure")

func (f *ebfFault) hit() error {
	f.calls++
	if f.calls == f.target {
		return errEbfInjected
	}
	return nil
}

type ebfReader struct {
	portlc.ExportReader
	f *ebfFault
}

func (r ebfReader) ChainHeads(ctx context.Context, tenant uuid.UUID) ([]portlc.ExportChainHead, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.ChainHeads(ctx, tenant)
}

func (r ebfReader) EvidencePage(ctx context.Context, tenant, chain uuid.UUID, after int64, limit int) ([]portlc.ExportEntry, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.EvidencePage(ctx, tenant, chain, after, limit)
}

func (r ebfReader) ChecksPage(ctx context.Context, tenant, after uuid.UUID, limit int) ([]portlc.ExportCheck, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.ChecksPage(ctx, tenant, after, limit)
}

func (r ebfReader) RowsPage(ctx context.Context, table string, tenant, after uuid.UUID, limit int) ([]portlc.ExportRow, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.RowsPage(ctx, table, tenant, after, limit)
}

func (r ebfReader) DocumentsPage(ctx context.Context, tenant, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.DocumentsPage(ctx, tenant, after, limit)
}

func (r ebfReader) FilesPage(ctx context.Context, tenant, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.FilesPage(ctx, tenant, after, limit)
}

func (r ebfReader) SealedPage(ctx context.Context, kind string, tenant, after uuid.UUID, limit int) ([]portlc.ExportSealed, error) {
	if err := r.f.hit(); err != nil {
		return nil, err
	}
	return r.ExportReader.SealedPage(ctx, kind, tenant, after, limit)
}

type ebfObjects struct {
	port.ObjectStore
	f *ebfFault
}

func (o ebfObjects) Get(ctx context.Context, key, version string) (io.ReadCloser, error) {
	if err := o.f.hit(); err != nil {
		return nil, err
	}
	return o.ObjectStore.Get(ctx, key, version)
}

func (o ebfObjects) StartUpload(ctx context.Context, key string, md map[string]string) (string, error) {
	if err := o.f.hit(); err != nil {
		return "", err
	}
	return o.ObjectStore.StartUpload(ctx, key, md)
}

func (o ebfObjects) UploadPart(ctx context.Context, key, id string, n int32, body []byte) error {
	if err := o.f.hit(); err != nil {
		return err
	}
	return o.ObjectStore.UploadPart(ctx, key, id, n, body)
}

func (o ebfObjects) CompleteUpload(ctx context.Context, key, id string) (string, error) {
	if err := o.f.hit(); err != nil {
		return "", err
	}
	return o.ObjectStore.CompleteUpload(ctx, key, id)
}

type ebfSealed struct {
	port.SealedObjects
	f *ebfFault
}

func (o ebfSealed) GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error) {
	if err := o.f.hit(); err != nil {
		return nil, nil, err
	}
	return o.SealedObjects.GetSealed(ctx, key)
}

type ebfKeys struct {
	port.KeyService
	f *ebfFault
}

func (k ebfKeys) DataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	if err := k.f.hit(); err != nil {
		return nil, err
	}
	return k.KeyService.DataKey(ctx, tenant, table, row)
}

func (k ebfKeys) UnwrapDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	if err := k.f.hit(); err != nil {
		return nil, err
	}
	return k.KeyService.UnwrapDataKey(ctx, tenant, table, row, wrapped)
}

type ebfRecordKeys struct {
	port.RecordKeys
	f *ebfFault
}

func (k ebfRecordKeys) RecordsDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	if err := k.f.hit(); err != nil {
		return nil, err
	}
	return k.RecordKeys.RecordsDataKey(ctx, tenant, table, row)
}

type ebfCrypto struct {
	port.Encrypter
	f *ebfFault
}

func (c ebfCrypto) Decrypt(ctx context.Context, tenant uuid.UUID, items []port.Protected) ([][]byte, error) {
	if err := c.f.hit(); err != nil {
		return nil, err
	}
	return c.Encrypter.Decrypt(ctx, tenant, items)
}

type ebfSigning struct {
	port.SigningKeys
	f *ebfFault
}

func (s ebfSigning) LatestVersion(ctx context.Context, tenant uuid.UUID) (int, error) {
	if err := s.f.hit(); err != nil {
		return 0, err
	}
	return s.SigningKeys.LatestVersion(ctx, tenant)
}

func (s ebfSigning) PublicKey(ctx context.Context, tenant uuid.UUID, version int) (crypto.PublicKey, error) {
	if err := s.f.hit(); err != nil {
		return nil, err
	}
	return s.SigningKeys.PublicKey(ctx, tenant, version)
}

func (s ebfSigning) Chain(ctx context.Context, tenant uuid.UUID, version int) ([]*x509.Certificate, error) {
	if err := s.f.hit(); err != nil {
		return nil, err
	}
	return s.SigningKeys.Chain(ctx, tenant, version)
}

func (s ebfSigning) Sign(ctx context.Context, tenant uuid.UUID, version int, digest []byte) ([]byte, int, error) {
	if err := s.f.hit(); err != nil {
		return nil, 0, err
	}
	return s.SigningKeys.Sign(ctx, tenant, version, digest)
}

type ebfStamps struct {
	port.Timestamps
	f *ebfFault
}

func (s ebfStamps) Stamp(ctx context.Context, sig []byte) ([]byte, time.Time, error) {
	if err := s.f.hit(); err != nil {
		return nil, time.Time{}, err
	}
	return s.Timestamps.Stamp(ctx, sig)
}

// TestExportBuilderAnswersEveryDependencyFailureAndAbortsItsUploads fails each dependency call of a build in turn, for a build
// that fits one part and for one that rolls over to several. A failure ends the build with that error and leaves no incomplete
// upload; the first run that no failure reaches succeeds.
func TestExportBuilderAnswersEveryDependencyFailureAndAbortsItsUploads(t *testing.T) {
	for _, partSize := range []int64{0, 700} {
		failed := 0
		for target := 1; ; target++ {
			r := newEBRig(t, partSize)
			f := &ebfFault{target: target}
			d := r.b.d
			d.Reader, d.Objects, d.Sealed, d.Keys = ebfReader{d.Reader, f}, ebfObjects{d.Objects, f}, ebfSealed{d.Sealed, f}, ebfKeys{d.Keys, f}
			d.Crypto, d.Signing, d.Stamps = ebfCrypto{d.Crypto, f}, ebfSigning{d.Signing, f}, ebfStamps{d.Stamps, f}
			d.RecordKeys = ebfRecordKeys{d.RecordKeys, f}
			r.b = NewExportBuilder(d)
			_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
			if f.calls < target {
				require.NoError(t, err, "part size %d: a build no failure reaches succeeds", partSize)
				break
			}
			failed++
			require.ErrorIs(t, err, errEbfInjected, "part size %d, call %d", partSize, target)
			assert.Empty(t, r.store.open(), "part size %d, call %d leaves an incomplete upload", partSize, target)
		}
		assert.Greater(t, failed, 20, "part size %d: the build makes many dependency calls", partSize)
	}
}

// ebpReader answers a full first page of every kind, then an empty one, so each paging loop of a build runs a second time. The
// rows alternate between protected, empty and redacted values.
type ebpReader struct {
	portlc.ExportReader
	text string
}

func (r ebpReader) ChainHeads(context.Context, uuid.UUID) ([]portlc.ExportChainHead, error) {
	return []portlc.ExportChainHead{{ChainKey: uuid.New(), LastSeq: exportPage}}, nil
}

func (r ebpReader) EvidencePage(_ context.Context, _, _ uuid.UUID, after int64, _ int) ([]portlc.ExportEntry, error) {
	if after != 0 {
		return nil, nil
	}
	out := make([]portlc.ExportEntry, exportPage)
	for i := range out {
		out[i] = portlc.ExportEntry{ID: uuid.New(), Seq: int64(i + 1), EntryType: "A", Payload: []byte(`{}`), Hash: "h"}
	}
	return out, nil
}

func (r ebpReader) ChecksPage(_ context.Context, _, after uuid.UUID, _ int) ([]portlc.ExportCheck, error) {
	if after != uuid.Nil {
		return nil, nil
	}
	out := make([]portlc.ExportCheck, exportPage)
	for i := range out {
		out[i] = portlc.ExportCheck{ID: uuid.New(), Kind: "tenant"}
	}
	return out, nil
}

func (r ebpReader) RowsPage(_ context.Context, table string, _, after uuid.UUID, _ int) ([]portlc.ExportRow, error) {
	if table != "tender" || after != uuid.Nil {
		return nil, nil
	}
	out := make([]portlc.ExportRow, exportPage)
	for i := range out {
		out[i] = portlc.ExportRow{ID: uuid.New(), Body: []byte(`{}`)}
		switch i % 3 {
		case 0:
			out[i].Protected = "enc:" + r.text
		case 2:
			out[i].Protected = lifecycle.Redacted
		}
	}
	return out, nil
}

func (r ebpReader) DocumentsPage(ctx context.Context, tenant, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	if after != uuid.Nil {
		return nil, nil
	}
	one, err := r.ExportReader.DocumentsPage(ctx, tenant, after, limit)
	if err != nil || len(one) == 0 {
		return one, err
	}
	out := make([]portlc.ExportDocument, exportPage)
	for i := range out {
		out[i] = one[0]
		out[i].ID = uuid.New()
	}
	return out, nil
}

func (r ebpReader) FilesPage(_ context.Context, _, after uuid.UUID, _ int) ([]portlc.ExportDocument, error) {
	if after != uuid.Nil {
		return nil, nil
	}
	out := make([]portlc.ExportDocument, exportPage)
	for i := range out {
		out[i] = portlc.ExportDocument{ID: uuid.New(), ScanState: "infected"}
	}
	return out, nil
}

func (r ebpReader) SealedPage(ctx context.Context, kind string, tenant, after uuid.UUID, limit int) ([]portlc.ExportSealed, error) {
	if after != uuid.Nil {
		return nil, nil
	}
	one, err := r.ExportReader.SealedPage(ctx, kind, tenant, after, limit)
	if err != nil || len(one) == 0 {
		return one, err
	}
	out := make([]portlc.ExportSealed, exportPage)
	for i := range out {
		out[i] = one[0]
	}
	return out, nil
}

func TestExportBuilderReadsEveryPageOfAFullListing(t *testing.T) {
	r := newEBRig(t, 0)
	d := r.b.d
	d.Reader = ebpReader{ExportReader: d.Reader, text: "not json"}
	d.Objects = ebpForeignBody{ObjectStore: d.Objects, body: r.docSealed}
	r.b = NewExportBuilder(d)
	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
	require.NoError(t, err)
	files := unzipAll(t, r.object(t, "part-0001.zip"))
	assert.Equal(t, (exportPage+2)/3, strings.Count(string(files["records/tender-0001.ndjson"]), `"protected":"not json"`),
		"a plain text stands as a JSON string; an empty or redacted value is not decrypted")
	assert.Equal(t, exportPage, strings.Count(string(files["evidence/checkpoints-0001.ndjson"]), "\n"), "both pages of checks are written")
}

func TestExportBuilderWritesAChainOfCertificatesAndNothingForATenantWithoutChains(t *testing.T) {
	r := newEBRig(t, 0)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "export test"}, NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<31, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	d := r.b.d
	d.Signing = ebpSigning{SigningKeys: d.Signing, chain: []*x509.Certificate{cert}}
	d.Reader = ebpNoChains{ExportReader: d.Reader}
	r.b = NewExportBuilder(d)
	_, _, err = r.b.Build(context.Background(), r.tenant, r.export)
	require.NoError(t, err)
	files := unzipAll(t, r.object(t, "part-0001.zip"))
	assert.Contains(t, string(files["keys/v1-chain.pem"]), "BEGIN CERTIFICATE")
	assert.Equal(t, "[]", string(files["evidence/chain_heads.json"]))
}

type ebpSigning struct {
	port.SigningKeys
	chain []*x509.Certificate
}

func (s ebpSigning) Chain(context.Context, uuid.UUID, int) ([]*x509.Certificate, error) {
	return s.chain, nil
}

type ebpNoChains struct{ portlc.ExportReader }

func (ebpNoChains) ChainHeads(context.Context, uuid.UUID) ([]portlc.ExportChainHead, error) {
	return nil, nil
}

func TestExportBuilderRefusesWhatItCannotOpen(t *testing.T) {
	foreign, err := envelope.SealAll(datakey.New(t), []byte("sealed under another key"))
	require.NoError(t, err)
	cases := map[string]func(r *ebRig, d *ExportBuilderDeps){
		"a data key the key service refuses":  func(_ *ebRig, d *ExportBuilderDeps) { d.RecordKeys = ebpKeyDown{RecordKeys: d.RecordKeys} },
		"a public key of an unsupported type": func(_ *ebRig, d *ExportBuilderDeps) { d.Signing = ebpBadPublic{SigningKeys: d.Signing} },
		"a document body sealed under another key": func(_ *ebRig, d *ExportBuilderDeps) {
			d.Objects = ebpForeignBody{ObjectStore: d.Objects, body: foreign}
		},
		"a sealed object sealed under another key": func(r *ebRig, d *ExportBuilderDeps) {
			d.Sealed = ebpForeignSealed{SealedObjects: d.Sealed, body: foreign, wrapped: r.artWrapped}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := newEBRig(t, 0)
			d := r.b.d
			change(r, &d)
			r.b = NewExportBuilder(d)
			_, _, err := r.b.Build(context.Background(), r.tenant, r.export)
			require.Error(t, err)
			assert.Empty(t, r.store.open(), "a refused build leaves no incomplete upload")
		})
	}
}

func TestExportBuilderCountsATamperedObjectOnce(t *testing.T) {
	foreign, err := envelope.SealAll(datakey.New(t), []byte("sealed under another key"))
	require.NoError(t, err)
	cases := map[string]func(r *ebRig, d *ExportBuilderDeps){
		"a tampered document body": func(_ *ebRig, d *ExportBuilderDeps) {
			d.Objects = ebpForeignBody{ObjectStore: d.Objects, body: foreign}
		},
		"a tampered sealed object": func(r *ebRig, d *ExportBuilderDeps) {
			d.Sealed = ebpForeignSealed{SealedObjects: d.Sealed, body: foreign, wrapped: r.artWrapped}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := newEBRig(t, 0)
			m := mocks.NewMockMetrics(gomock.NewController(t))
			m.EXPECT().DecryptFailure("tampered").Times(1)
			d := r.b.d
			d.Metrics = m
			change(r, &d)
			_, _, err := NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
			require.ErrorIs(t, err, envelope.ErrTampered)
		})
	}
	t.Run("a clean build counts nothing", func(t *testing.T) {
		r := newEBRig(t, 0)
		d := r.b.d
		d.Metrics = mocks.NewMockMetrics(gomock.NewController(t))
		_, _, err := NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
		require.NoError(t, err)
	})
}

func TestExportBuilderRefusesADocumentObjectThatLostItsTrailingParts(t *testing.T) {
	r := newEBRig(t, 0)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().DecryptFailure("tampered").Times(1)
	d := r.b.d
	d.Metrics = m
	d.Reader = ebpDocSize{ExportReader: d.Reader, size: 2 * envelope.PartSize}
	_, _, err := NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
	require.ErrorIs(t, err, envelope.ErrTampered, "the row records more plain bytes than the object holds (LLD §7.2.19)")
	assert.Empty(t, r.store.open(), "a refused build leaves no incomplete upload")
}

func TestExportBuilderRefusesASealedObjectThatDiffersFromTheHashOfItsRow(t *testing.T) {
	r := newEBRig(t, 0)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().DecryptFailure("tampered").Times(1)
	d := r.b.d
	d.Metrics = m
	d.Reader = ebpSealedHash{ExportReader: d.Reader, hash: strings.Repeat("0", 64)}
	_, _, err := NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
	require.ErrorIs(t, err, envelope.ErrTampered, "the plain bytes differ from the hash the row keeps (LLD §7.2.19)")
	assert.Empty(t, r.store.open(), "a refused build leaves no incomplete upload")
}

func TestExportBuilderRefusesADocumentThatDiffersFromTheHashOfItsRow(t *testing.T) {
	r := newEBRig(t, 0)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().DecryptFailure("tampered").Times(1)
	d := r.b.d
	d.Metrics = m
	d.Reader = ebpDocHash{ExportReader: d.Reader, hash: strings.Repeat("0", 64)}
	_, _, err := NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
	require.ErrorIs(t, err, envelope.ErrTampered, "the size matches and the bytes do not (LLD §7.2.19)")
	assert.Empty(t, r.store.open(), "a refused build leaves no incomplete upload")

	d.Metrics, d.Reader = nil, ebpDocHash{ExportReader: d.Reader, hash: "not hex"}
	_, _, err = NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
	require.Error(t, err)
}

func TestExportBuilderClosesEveryDataKey(t *testing.T) {
	cases := map[string]func(d *ExportBuilderDeps){
		"a clean build": func(*ExportBuilderDeps) {},
		"a document with other hash": func(d *ExportBuilderDeps) {
			d.Reader = ebpDocHash{ExportReader: d.Reader, hash: strings.Repeat("0", 64)}
		},
		"a sealed object with other hash": func(d *ExportBuilderDeps) {
			d.Reader = ebpSealedHash{ExportReader: d.Reader, hash: strings.Repeat("0", 64)}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := newEBRig(t, 0)
			d := r.b.d
			change(&d)
			var handed []*libenv.DataKey
			d.Keys = ebpHanded{KeyService: d.Keys, handed: &handed}
			d.RecordKeys = ebpHandedRecords{RecordKeys: d.RecordKeys, handed: &handed}
			_, _, _ = NewExportBuilder(d).Build(context.Background(), r.tenant, r.export)
			require.NotEmpty(t, handed)
			for i, key := range handed {
				assert.True(t, datakey.Closed(key), "key %d", i)
			}
		})
	}
}

// ebpHanded keeps every data key the key service handed out.
type ebpHanded struct {
	port.KeyService
	handed *[]*libenv.DataKey
}

func (k ebpHanded) keep(key *libenv.DataKey, err error) (*libenv.DataKey, error) {
	if key != nil {
		*k.handed = append(*k.handed, key)
	}
	return key, err
}

type ebpHandedRecords struct {
	port.RecordKeys
	handed *[]*libenv.DataKey
}

func (k ebpHandedRecords) RecordsDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	return ebpHanded{handed: k.handed}.keep(k.RecordKeys.RecordsDataKey(ctx, tenant, table, row))
}

func (k ebpHanded) UnwrapDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	return k.keep(k.KeyService.UnwrapDataKey(ctx, tenant, table, row, wrapped))
}

func (k ebpHandedRecords) UnwrapRecordsDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	return ebpHanded{handed: k.handed}.keep(k.RecordKeys.UnwrapRecordsDataKey(ctx, tenant, table, row, wrapped))
}

// ebpDocHash records every document with one plain hash.
type ebpDocHash struct {
	portlc.ExportReader
	hash string
}

func (r ebpDocHash) DocumentsPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	docs, err := r.ExportReader.DocumentsPage(ctx, tenantID, after, limit)
	for i := range docs {
		docs[i].ContentHash = r.hash
	}
	return docs, err
}

var hashOfDocumentBytes = func() string { s := sha256.Sum256([]byte("document bytes")); return hex.EncodeToString(s[:]) }()

// sealedPDFHash is the SHA-256 the rig's artifact row keeps for its plain bytes.
var sealedPDFHash = func() string { s := sha256.Sum256([]byte("signed pdf")); return hex.EncodeToString(s[:]) }()

// ebpSealedHash records every sealed object with one plain hash.
type ebpSealedHash struct {
	portlc.ExportReader
	hash string
}

func (r ebpSealedHash) SealedPage(ctx context.Context, kind string, tenant, after uuid.UUID, limit int) ([]portlc.ExportSealed, error) {
	rows, err := r.ExportReader.SealedPage(ctx, kind, tenant, after, limit)
	for i := range rows {
		rows[i].SealedHash = r.hash
	}
	return rows, err
}

type ebpKeyDown struct{ port.RecordKeys }

func (ebpKeyDown) RecordsDataKey(context.Context, uuid.UUID, string, uuid.UUID) (*libenv.DataKey, error) {
	return nil, errors.New("key service down")
}

// ebpOpensWith answers every unwrap with one key.
type ebpOpensWith struct {
	port.KeyService
	key *libenv.DataKey
}

func (k ebpOpensWith) UnwrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
	return k.key, nil
}

type ebpBadPublic struct{ port.SigningKeys }

func (ebpBadPublic) PublicKey(context.Context, uuid.UUID, int) (crypto.PublicKey, error) {
	return "not a key", nil
}

// ebpDocSize records every document with one plain size.
type ebpDocSize struct {
	portlc.ExportReader
	size int64
}

func (r ebpDocSize) DocumentsPage(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]portlc.ExportDocument, error) {
	docs, err := r.ExportReader.DocumentsPage(ctx, tenantID, after, limit)
	for i := range docs {
		docs[i].SizeBytes = r.size
	}
	return docs, err
}

type ebpForeignBody struct {
	port.ObjectStore
	body []byte
}

func (o ebpForeignBody) Get(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(o.body)), nil
}

type ebpForeignSealed struct {
	port.SealedObjects
	body    []byte
	wrapped string
}

func (o ebpForeignSealed) GetSealed(context.Context, string) ([]byte, map[string]string, error) {
	return o.body, map[string]string{"wrapped-data-key": o.wrapped}, nil
}

// TestExportBuilderStopsWhenAPartCannotBeUploadedWhileAFileIsWritten writes a document larger than a sealed part, so the upload
// fails inside the file's own write, and the build ends with that error and no incomplete upload.
func TestExportBuilderStopsWhenAPartCannotBeUploadedWhileAFileIsWritten(t *testing.T) {
	r := newEBRig(t, 0)
	bigKey := datakey.New(t)
	big, err := envelope.SealAll(bigKey, bytes.Repeat([]byte{1}, envelope.PartSize+1))
	require.NoError(t, err)
	d := r.b.d
	d.Objects = ebpForeignBody{ObjectStore: d.Objects, body: big}
	d.Reader = ebpDocSize{ExportReader: d.Reader, size: envelope.PartSize + 1}
	d.Keys = ebpOpensWith{KeyService: d.Keys, key: bigKey}
	r.b = NewExportBuilder(d)
	r.store.failPutOn = "part-0001.zip"
	_, _, err = r.b.Build(context.Background(), r.tenant, r.export)
	require.ErrorContains(t, err, "upload export part")
	assert.Empty(t, r.store.open())
}

// ebSubmissions lists one Submission record beside what the rig lists, stored with no wrapped key.
type ebSubmissions struct {
	portlc.ExportReader
	id uuid.UUID
}

func (r ebSubmissions) SealedPage(ctx context.Context, kind string, tenant, after uuid.UUID, limit int) ([]portlc.ExportSealed, error) {
	if kind == lifecycle.SealedSubmission {
		return []portlc.ExportSealed{{ID: r.id, ObjectKey: "sub-object"}}, nil
	}
	return r.ExportReader.SealedPage(ctx, kind, tenant, after, limit)
}

type ebPlainSealed struct{ port.SealedObjects }

func (s ebPlainSealed) GetSealed(ctx context.Context, key string) ([]byte, map[string]string, error) {
	if key == "sub-object" {
		return []byte("submitted offer"), nil, nil
	}
	return s.SealedObjects.GetSealed(ctx, key)
}

func TestExportBuilderWritesASubmissionRecordAndAnUnwrappedObjectAsStored(t *testing.T) {
	r := newEBRig(t, 0)
	id := uuid.New()
	r.b.d.Reader = ebSubmissions{ExportReader: r.b.d.Reader, id: id}
	r.b.d.Sealed = ebPlainSealed{r.b.d.Sealed}

	_, _, err := r.b.Build(context.Background(), r.tenant, r.export)

	require.NoError(t, err)
	files := unzipAll(t, r.object(t, "part-0001.zip"))
	assert.Equal(t, "submitted offer", string(files["submissions/"+id.String()]))
}
