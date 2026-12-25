package lifecycle

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash"
	"io"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/filecontent"
)

const (
	// lineFileBytes is the plain size at which a file of rows starts its next file.
	lineFileBytes = 64 << 20
	exportPage    = 200
	// zipSlack is what a part keeps free for the zip's own directory records past the files it was sized for.
	zipSlack = 4 << 20
	// contentTable names the row a Deliverable file's data key is bound to.
	contentTable = "content_version"
)

type ExportBuilderDeps struct {
	Reader  portlc.ExportReader
	Objects port.ObjectStore
	Sealed  port.SealedObjects
	Keys    port.KeyService
	// RecordKeys issues the data keys of the export's own objects.
	RecordKeys port.RecordKeys
	Crypto     port.Encrypter
	Signing    port.SigningKeys
	Stamps     port.Timestamps
	// PartSize is the most plain bytes of a part; zero is lifecycle.ExportPartSize.
	PartSize int64
	Now      func() time.Time
	// Metrics counts a tampered object read; nil counts nothing.
	Metrics port.Metrics
}

// ExportBuilder writes a tenant's export to the document bucket (§19.6 export).
type ExportBuilder struct{ d ExportBuilderDeps }

func NewExportBuilder(d ExportBuilderDeps) *ExportBuilder {
	if d.PartSize == 0 {
		d.PartSize = lifecycle.ExportPartSize
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &ExportBuilder{d: d}
}

type manifestFile struct {
	Path      string `json:"path"`
	Part      string `json:"part"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type manifestLeftOut struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type manifest struct {
	LeftOut  []manifestLeftOut      `json:"left_out"`
	ExportID uuid.UUID              `json:"export_id"`
	TenantID uuid.UUID              `json:"tenant_id"`
	BuiltAt  time.Time              `json:"built_at"`
	Files    []manifestFile         `json:"files"`
	Parts    []lifecycle.ExportPart `json:"parts"`
}

type manifestSeal struct {
	ManifestSHA256 string    `json:"manifest_sha256"`
	KeyVersion     int       `json:"key_version"`
	Signature      string    `json:"signature"`
	TimestampToken string    `json:"timestamp_token"`
	TimestampedAt  time.Time `json:"timestamped_at"`
}

// Build writes every part, the manifest and its seal under tenants/{tenant}/export/, replacing the objects of an earlier
// attempt, and answers the parts with the manifest and its seal listed last, and the manifest's SHA-256.
func (b *ExportBuilder) Build(ctx context.Context, tenantID, exportID uuid.UUID) (parts []lifecycle.ExportPart, manifestSHA string, err error) {
	w := &exportWriter{b: b, ctx: ctx, tenant: tenantID, export: exportID, leftOut: []manifestLeftOut{}}
	defer func() {
		if err != nil {
			w.abortOpen()
		}
	}()
	if err := w.evidence(); err != nil {
		return nil, "", err
	}
	if err := w.records(); err != nil {
		return nil, "", err
	}
	if err := w.files("documents/", lifecycle.DocumentTable, b.d.Reader.DocumentsPage); err != nil {
		return nil, "", err
	}
	if err := w.files("deliverable_files/", contentTable, b.d.Reader.FilesPage); err != nil {
		return nil, "", err
	}
	for _, kind := range []string{lifecycle.SealedArtifact, lifecycle.SealedSubmission} {
		if err := w.sealed(kind); err != nil {
			return nil, "", err
		}
	}
	if err := w.keys(); err != nil {
		return nil, "", err
	}
	if err := w.closePart(); err != nil {
		return nil, "", err
	}
	m := manifest{ExportID: exportID, TenantID: tenantID, BuiltAt: b.d.Now().UTC(), Files: w.entries, Parts: w.parts, LeftOut: w.leftOut}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, "", err
	}
	mSum := sha256.Sum256(body)
	manifestPart, err := w.single(lifecycle.ManifestName, body)
	if err != nil {
		return nil, "", err
	}
	sig, version, err := b.d.Signing.Sign(ctx, tenantID, 0, mSum[:])
	if err != nil {
		return nil, "", fmt.Errorf("sign export manifest: %w", err)
	}
	token, at, err := b.d.Stamps.Stamp(ctx, sig)
	if err != nil {
		return nil, "", fmt.Errorf("timestamp export manifest: %w", err)
	}
	seal, err := json.Marshal(manifestSeal{
		ManifestSHA256: hex.EncodeToString(mSum[:]), KeyVersion: version, Signature: base64.StdEncoding.EncodeToString(sig),
		TimestampToken: base64.StdEncoding.EncodeToString(token), TimestampedAt: at.UTC(),
	})
	if err != nil {
		return nil, "", err
	}
	sealPart, err := w.single(lifecycle.ManifestSealName, seal)
	if err != nil {
		return nil, "", err
	}
	return append(append([]lifecycle.ExportPart{}, w.parts...), manifestPart, sealPart), hex.EncodeToString(mSum[:]), nil
}

// exportWriter holds the part being written.
type exportWriter struct {
	b      *ExportBuilder
	ctx    context.Context
	tenant uuid.UUID
	export uuid.UUID
	// sinks are the uploads started, so a failed build aborts the ones it did not complete.
	sinks []*partSink

	parts   []lifecycle.ExportPart
	entries []manifestFile
	leftOut []manifestLeftOut
	sink    *partSink
	zw      *zip.Writer
	// content is the file bytes handed to the open part; the sink's own count lags behind the zip writer's buffer.
	content int64
}

// entry is one file of the zip being written.
type entry struct {
	w     *exportWriter
	path  string
	part  string
	sum   hash.Hash
	size  int64
	inner io.Writer
}

func (e *entry) Write(p []byte) (int, error) {
	e.sum.Write(p)
	e.size += int64(len(p))
	e.w.content += int64(len(p))
	return e.inner.Write(p)
}

func (e *entry) end() {
	e.w.entries = append(e.w.entries, manifestFile{Path: e.path, Part: e.part, SizeBytes: e.size, SHA256: hex.EncodeToString(e.sum.Sum(nil))})
}

// begin opens a file of the zip, starting the next part first when the file would not fit in this one. sizeHint is the
// plain size, or the most a file of unknown size can reach.
func (w *exportWriter) begin(path string, sizeHint int64) (*entry, error) {
	if w.sink != nil && w.content+sizeHint+zipSlack > w.b.d.PartSize && w.content > 0 {
		if err := w.closePart(); err != nil {
			return nil, err
		}
	}
	if w.sink == nil {
		sink, err := w.newSink(lifecycle.PartNameOf(len(w.parts) + 1))
		if err != nil {
			return nil, err
		}
		w.sink, w.zw = sink, zip.NewWriter(sink)
	}
	inner, err := w.zw.CreateHeader(&zip.FileHeader{Name: path, Method: zip.Store, Modified: w.b.d.Now().UTC()})
	if err != nil {
		return nil, err
	}
	return &entry{w: w, path: path, part: w.sink.name, sum: sha256.New(), inner: inner}, nil
}

// newSink starts the multipart upload of a file and records it with the writer.
func (w *exportWriter) newSink(name string) (*partSink, error) {
	sink, err := w.b.newSink(w.ctx, w.tenant, w.export, name)
	if err != nil {
		return nil, err
	}
	w.sinks = append(w.sinks, sink)
	return sink, nil
}

// abortOpen aborts every upload the build started and did not complete, so a failed build leaves no incomplete multipart
// upload in the bucket. It runs after the build's context may have ended, outside any transaction, and a failed abort does
// not replace the build's error; the bucket's lifecycle rule for incomplete uploads removes what stays.
func (w *exportWriter) abortOpen() {
	ctx := context.WithoutCancel(w.ctx)
	for _, s := range w.sinks {
		s.dataKey.Close()
		if !s.completed {
			_ = w.b.d.Objects.AbortUpload(ctx, s.key, s.uploadID)
		}
	}
}

func (w *exportWriter) closePart() error {
	if w.sink == nil {
		return nil
	}
	if err := w.zw.Close(); err != nil {
		return err
	}
	part, err := w.sink.close()
	if err != nil {
		return err
	}
	w.parts = append(w.parts, part)
	w.sink, w.zw, w.content = nil, nil, 0
	return nil
}

// bytes adds a small file of known content.
func (w *exportWriter) bytes(path string, body []byte) error {
	e, err := w.begin(path, int64(len(body)))
	if err != nil {
		return err
	}
	if _, err := e.Write(body); err != nil {
		return err
	}
	e.end()
	return nil
}

// single writes a one-file object that is not a zip, under its own name: the manifest and its seal.
func (w *exportWriter) single(name string, body []byte) (lifecycle.ExportPart, error) {
	sink, err := w.newSink(name)
	if err != nil {
		return lifecycle.ExportPart{}, err
	}
	if _, err := sink.Write(body); err != nil {
		return lifecycle.ExportPart{}, err
	}
	return sink.close()
}

// lines writes rows as JSON lines, one file after another as each reaches lineFileBytes.
type lines struct {
	w    *exportWriter
	base string
	seq  int
	cur  *entry
}

func (l *lines) add(row any) error {
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if l.cur != nil && l.cur.size+int64(len(b)) > lineFileBytes {
		l.end()
	}
	if l.cur == nil {
		l.seq++
		if l.cur, err = l.w.begin(fmt.Sprintf("%s-%04d.ndjson", l.base, l.seq), lineFileBytes); err != nil {
			return err
		}
	}
	_, err = l.cur.Write(b)
	return err
}

func (l *lines) end() {
	if l.cur != nil {
		l.cur.end()
		l.cur = nil
	}
}

// evidence writes the chain heads, every chain's entries with their texts, and the integrity checks (§19.6 export steps 1 to 3).
func (w *exportWriter) evidence() error {
	heads, err := w.b.d.Reader.ChainHeads(w.ctx, w.tenant)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(heads)
	if err != nil {
		return err
	}
	if err := w.bytes("evidence/chain_heads.json", headsJSON(heads, raw)); err != nil {
		return err
	}
	for _, h := range heads {
		out := &lines{w: w, base: "evidence/" + h.ChainKey.String()}
		var after int64
		for {
			page, err := w.b.d.Reader.EvidencePage(w.ctx, w.tenant, h.ChainKey, after, exportPage)
			if err != nil {
				return err
			}
			texts, err := w.entryTexts(page)
			if err != nil {
				return err
			}
			for _, e := range page {
				if err := out.add(entryLine(e, texts[e.ID])); err != nil {
					return err
				}
			}
			if len(page) < exportPage {
				break
			}
			after = page[len(page)-1].Seq
		}
		out.end()
	}
	checks := &lines{w: w, base: "evidence/checkpoints"}
	after := uuid.Nil
	for {
		page, err := w.b.d.Reader.ChecksPage(w.ctx, w.tenant, after, exportPage)
		if err != nil {
			return err
		}
		for _, c := range page {
			if err := checks.add(c); err != nil {
				return err
			}
		}
		if len(page) < exportPage {
			break
		}
		after = page[len(page)-1].ID
	}
	checks.end()
	return nil
}

// headsJSON is the chain heads as a JSON array; a tenant with no chain writes an empty array.
func headsJSON(heads []portlc.ExportChainHead, raw []byte) []byte {
	if len(heads) == 0 {
		return []byte("[]")
	}
	return raw
}

// entryTexts decrypts the texts of a page of entries in one call. An erased text carries none.
func (w *exportWriter) entryTexts(page []portlc.ExportEntry) (map[uuid.UUID]json.RawMessage, error) {
	var held []port.Protected
	var ids []uuid.UUID
	for _, e := range page {
		if e.TextProtected == nil || e.TextErasedAt != nil || *e.TextProtected == "" || *e.TextProtected == lifecycle.Redacted {
			continue
		}
		held = append(held, port.Protected{Table: lifecycle.TableEntryText, RowID: e.ID, Ciphertext: *e.TextProtected})
		ids = append(ids, e.ID)
	}
	out := map[uuid.UUID]json.RawMessage{}
	if len(held) == 0 {
		return out, nil
	}
	plain, err := w.b.d.Crypto.Decrypt(w.ctx, w.tenant, held)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if lifecycle.IsTombstone(plain[i]) {
			continue
		}
		out[id] = protectedJSON(plain[i])
	}
	return out, nil
}

// protectedJSON is a decrypted value as JSON: JSON stays as it is and a plain text becomes a JSON string.
func protectedJSON(plain []byte) json.RawMessage {
	if json.Valid(plain) {
		return plain
	}
	b, _ := json.Marshal(string(plain))
	return b
}

func entryLine(e portlc.ExportEntry, text json.RawMessage) map[string]any {
	return map[string]any{
		"id": e.ID, "occurred_at": e.OccurredAt.UTC().Format(evidence.OccurredAtLayout), "seq": e.Seq, "entry_type": e.EntryType,
		"actor_kind": e.ActorKind, "actor_subject_id": e.ActorSubjectID, "actor_sub_at_time": e.ActorSubAtTime, "trace_id": e.TraceID,
		"payload": json.RawMessage(e.Payload), "caused_by_entry_id": e.CausedByEntry, "prev_hash": e.PrevHash, "hash": e.Hash,
		"text": text, "text_sha256": e.TextSHA256, "text_author_subject_id": e.TextAuthor, "text_erased_at": e.TextErasedAt,
	}
}

// records writes each record table as JSON lines with its protected column decrypted (§19.6 export step 1).
func (w *exportWriter) records() error {
	for _, t := range lifecycle.ExportTables {
		out := &lines{w: w, base: "records/" + t.Name}
		after := uuid.Nil
		for {
			page, err := w.b.d.Reader.RowsPage(w.ctx, t.Name, w.tenant, after, exportPage)
			if err != nil {
				return err
			}
			texts, err := w.rowTexts(t, page)
			if err != nil {
				return err
			}
			for _, r := range page {
				row := map[string]any{"id": r.ID, "row": json.RawMessage(r.Body)}
				if t.Protected {
					row["protected"] = texts[r.ID]
				}
				if err := out.add(row); err != nil {
					return err
				}
			}
			if len(page) < exportPage {
				break
			}
			after = page[len(page)-1].ID
		}
		out.end()
	}
	return nil
}

func (w *exportWriter) rowTexts(t lifecycle.ExportTable, page []portlc.ExportRow) (map[uuid.UUID]json.RawMessage, error) {
	out := map[uuid.UUID]json.RawMessage{}
	if !t.Protected {
		return out, nil
	}
	var held []port.Protected
	var ids []uuid.UUID
	for _, r := range page {
		if r.Protected == "" || r.Protected == lifecycle.Redacted {
			continue
		}
		held = append(held, port.Protected{Table: t.Name, RowID: r.ID, Ciphertext: r.Protected})
		ids = append(ids, r.ID)
	}
	if len(held) == 0 {
		return out, nil
	}
	plain, err := w.b.d.Crypto.Decrypt(w.ctx, w.tenant, held)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if !lifecycle.IsTombstone(plain[i]) {
			out[id] = protectedJSON(plain[i])
		}
	}
	return out, nil
}

type filePage func(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]portlc.ExportDocument, error)

// files writes the decrypted bytes of every clean file of one kind and lists the others (§19.6 export steps 1 and 2).
func (w *exportWriter) files(dir, table string, read filePage) error {
	after := uuid.Nil
	for {
		page, err := read(w.ctx, w.tenant, after, exportPage)
		if err != nil {
			return err
		}
		for _, d := range page {
			path := dir + d.ID.String()
			if d.ScanState != string(authoring.ScanClean) {
				w.omit(path, "scan_"+d.ScanState)
				continue
			}
			// A clean row need not hold an encrypted object yet, or ever after a hash mismatch (§19.6 export step 2).
			if d.WrappedDataKey == "" {
				w.omit(path, "not_encrypted")
				continue
			}
			if err := w.file(path, table, d); err != nil {
				return err
			}
		}
		if len(page) < exportPage {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func (w *exportWriter) omit(path, reason string) {
	w.leftOut = append(w.leftOut, manifestLeftOut{Path: path, Reason: reason})
}

func (w *exportWriter) file(path, table string, d portlc.ExportDocument) error {
	plain, err := filecontent.OpenWith(w.ctx, w.b.d.Objects, w.b.d.Keys.UnwrapDataKey, table, envelope.StoredFile{
		TenantID: w.tenant, ObjectKey: d.ObjectKey, ObjectVersionID: d.ObjectVersionID, WrappedKey: d.WrappedDataKey,
		BoundRowID: d.KeyRowID, Size: d.SizeBytes, SHA256: d.ContentHash,
	})
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = plain.Close() }()
	e, err := w.begin(path, d.SizeBytes)
	if err != nil {
		return err
	}
	if _, err := io.Copy(e, port.TamperCounting(w.b.d.Metrics, plain)); err != nil {
		return fmt.Errorf("decrypt %s: %w", path, err)
	}
	e.end()
	return nil
}

// openSealed opens a sealed object with its wrapped key and checks it against the hash its row keeps (LLD §7.2.19).
func (w *exportWriter) openSealed(kind string, s portlc.ExportSealed, wrapped string, body []byte) ([]byte, error) {
	key, err := w.b.d.RecordKeys.UnwrapRecordsDataKey(w.ctx, w.tenant, kind, s.ID, wrapped)
	if err != nil {
		return nil, fmt.Errorf("unwrap sealed key: %w", err)
	}
	defer key.Close()
	plain, err := io.ReadAll(envelope.NewDecryptReader(key, envelope.PlainSize(int64(len(body))), bytes.NewReader(body)))
	if err != nil {
		_ = port.CountTampered(w.b.d.Metrics, err)
		return nil, fmt.Errorf("decrypt sealed object %s: %w", s.ID, err)
	}
	if sum := sha256.Sum256(plain); hex.EncodeToString(sum[:]) != s.SealedHash {
		err := fmt.Errorf("sealed object %s differs from the hash its row keeps: %w", s.ID, envelope.ErrTampered)
		_ = port.CountTampered(w.b.d.Metrics, err)
		return nil, err
	}
	return plain, nil
}

// sealed writes the decrypted signed artifacts or Submission records of the artifact bucket.
func (w *exportWriter) sealed(kind string) error {
	after := uuid.Nil
	dir := map[string]string{lifecycle.SealedArtifact: "artifacts/", lifecycle.SealedSubmission: "submissions/"}[kind]
	for {
		page, err := w.b.d.Reader.SealedPage(w.ctx, kind, w.tenant, after, exportPage)
		if err != nil {
			return err
		}
		for _, s := range page {
			if s.FileState != "" {
				w.omit(dir+s.ID.String(), "scan_"+s.FileState)
				continue
			}
			body, meta, err := w.b.d.Sealed.GetSealed(w.ctx, s.ObjectKey)
			if err != nil {
				return fmt.Errorf("read sealed object: %w", err)
			}
			if wrapped := meta["wrapped-data-key"]; wrapped != "" {
				if body, err = w.openSealed(kind, s, wrapped, body); err != nil {
					return err
				}
			}
			if err := w.bytes(dir+s.ID.String(), body); err != nil {
				return err
			}
		}
		if len(page) < exportPage {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// keys writes the public key and the certificate chain of every sealing key version (§19.6 export step 4).
func (w *exportWriter) keys() error {
	latest, err := w.b.d.Signing.LatestVersion(w.ctx, w.tenant)
	if err != nil {
		return fmt.Errorf("sealing key version: %w", err)
	}
	for v := 1; v <= latest; v++ {
		pub, err := w.b.d.Signing.PublicKey(w.ctx, w.tenant, v)
		if err != nil {
			return fmt.Errorf("sealing public key %d: %w", v, err)
		}
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			return err
		}
		if err := w.bytes(fmt.Sprintf("keys/v%d-public.pem", v), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})); err != nil {
			return err
		}
		chain, err := w.b.d.Signing.Chain(w.ctx, w.tenant, v)
		if err != nil {
			return fmt.Errorf("sealing certificate chain %d: %w", v, err)
		}
		var certs []byte
		for _, c := range chain {
			certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
		}
		if err := w.bytes(fmt.Sprintf("keys/v%d-chain.pem", v), certs); err != nil {
			return err
		}
	}
	return nil
}

// partSink writes one export object: the wrapped data key's header, then the plain bytes sealed in parts of envelope.PartSize.
// It reports the plain size and SHA-256 on close.
type partSink struct {
	ctx      context.Context
	b        *ExportBuilder
	name     string
	key      string
	uploadID string
	// dataKey seals this part's object only; close releases it.
	dataKey *libenv.DataKey
	header  []byte
	buf     []byte
	envPart uint64
	s3Part  int32
	sum     hash.Hash
	size    int64
	// completed is true once the upload is complete, which a failed build leaves alone.
	completed bool
}

func (b *ExportBuilder) newSink(ctx context.Context, tenantID, exportID uuid.UUID, name string) (*partSink, error) {
	// The erasure key, as for every export object (§19.6 export step 6).
	plain, err := b.d.RecordKeys.RecordsDataKey(ctx, tenantID, lifecycle.DepartureTable, exportID)
	if err != nil {
		return nil, fmt.Errorf("export data key: %w", err)
	}
	wrapped := string(plain.Wrapped())
	key := lifecycle.ExportObjectKey(tenantID, name)
	upload, err := b.d.Objects.StartUpload(ctx, key, map[string]string{})
	if err != nil {
		plain.Close()
		return nil, fmt.Errorf("start export upload: %w", err)
	}
	header := binary.BigEndian.AppendUint32(nil, uint32(len(wrapped))) //nolint:gosec // a wrapped key is short
	header = append(header, wrapped...)
	return &partSink{ctx: ctx, b: b, name: name, key: key, uploadID: upload, dataKey: plain, header: header, sum: sha256.New()}, nil
}

func (s *partSink) Write(p []byte) (int, error) {
	s.sum.Write(p)
	s.size += int64(len(p))
	s.buf = append(s.buf, p...)
	for len(s.buf) >= envelope.PartSize {
		if err := s.flush(s.buf[:envelope.PartSize]); err != nil {
			return 0, err
		}
		s.buf = append(s.buf[:0], s.buf[envelope.PartSize:]...)
	}
	return len(p), nil
}

func (s *partSink) flush(plain []byte) error {
	s.envPart++
	sealed, err := envelope.SealPart(s.dataKey, s.envPart, plain)
	if err != nil {
		return err
	}
	body := sealed
	if s.s3Part == 0 {
		body = append(append([]byte{}, s.header...), sealed...)
	}
	s.s3Part++
	if err := s.b.d.Objects.UploadPart(s.ctx, s.key, s.uploadID, s.s3Part, body); err != nil {
		return fmt.Errorf("upload export part: %w", err)
	}
	return nil
}

// close writes the last part, which holds what is left or, for an empty object, one empty part, and completes the upload.
func (s *partSink) close() (lifecycle.ExportPart, error) {
	defer s.dataKey.Close()
	if len(s.buf) > 0 || s.s3Part == 0 {
		if err := s.flush(s.buf); err != nil {
			return lifecycle.ExportPart{}, err
		}
	}
	if _, err := s.b.d.Objects.CompleteUpload(s.ctx, s.key, s.uploadID); err != nil {
		return lifecycle.ExportPart{}, fmt.Errorf("complete export upload: %w", err)
	}
	s.completed = true
	return lifecycle.ExportPart{PartName: s.name, SizeBytes: s.size, SHA256: hex.EncodeToString(s.sum.Sum(nil))}, nil
}
