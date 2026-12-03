//go:build integration

package postgres_test

import (
	"archive/zip"
	"bytes"
	"context"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

type expandedRow struct {
	Name, Role, Source string
	Folder             *string
}

func expanded(t *testing.T, archive uuid.UUID) map[string]expandedRow {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT name, document_role, role_source::text, folder_path
		FROM document_version WHERE archive_version_id = $1`, archive)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]expandedRow{}
	for rows.Next() {
		var r expandedRow
		require.NoError(t, rows.Scan(&r.Name, &r.Role, &r.Source, &r.Folder))
		out[r.Name] = r
	}
	return out
}

func TestArchiveExpansionJob(t *testing.T) {
	e := newVersionsEnv(t)
	keys := fixedKeys{key: []byte("0123456789abcdef0123456789abcdef")}
	e.docs.WithKeys(keys)
	tid := e.tender(t)
	recordArchive := func(name string, body []byte) documents.Version {
		u := upload(name, body)
		u.MediaType = "application/zip"
		slots, err := e.docs.UploadURLs(e.ctx, e.id, tid, []documents.Upload{u}, true)
		require.NoError(t, err)
		e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), body)
		got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tid, []documents.Recording{{UploadID: slots[0].UploadID, Upload: u, Archive: true}})
		require.NoError(t, err)
		return got[0]
	}
	bundle := recordArchive("bundle.zip", zipOf(t, map[string]string{
		"boq.xlsx": "quantities", "drawings/": "", "drawings/site.pdf": "site plan", "inner.zip": "PK not expanded",
	}))
	unsafe := recordArchive("unsafe.zip", zipOf(t, map[string]string{"../escape.pdf": "x"}))

	pool := tenantPool(t, postgres.RoleLoop)
	lcStore, store, tx := pglc.NewStore(pool), pgdoc.NewStore(pool), postgres.NewTransactor(pool)
	encrypt := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 50, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		tx, store, svclc.NewLockGate(lcStore), e.objects, keys, postgres.NewOutbox(),
		svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), nopLog{})
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, svclc.NewLockGate(lcStore), store,
		e.objects, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), nil).WithKeys(keys)
	job := svcdoc.NewArchives(svcdoc.ArchiveConfig{
		MaxEntries: 10, MaxExpandedBytes: 1 << 20, MaxRatio: 100, Lease: time.Minute,
	}, tx, store, docs, nopLog{})
	ctx := context.Background()

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "an archive is expanded only once encrypted")
	_, err = encrypt.RunOnce(ctx)
	require.NoError(t, err)
	for range 2 {
		n, err = job.RunOnce(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "one archive per run")
	}

	rows := expanded(t, bundle.ID)
	require.Len(t, rows, 3, "the folder entry is not a file")
	assert.Equal(t, expandedRow{Name: "boq.xlsx", Role: "bill_of_quantities", Source: "claim"}, rows["boq.xlsx"], "the role is claimed from the file name")
	require.NotNil(t, rows["site.pdf"].Folder)
	assert.Equal(t, "drawings", *rows["site.pdf"].Folder)
	assert.Contains(t, rows, "inner.zip", "an archive inside the archive is an ordinary file")

	var state string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT archive_expansion::text FROM document_version WHERE id = $1`, bundle.ID).Scan(&state))
	assert.Equal(t, "done", state)
	var ingest, reason string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT ingest_state::text, quarantine_reason FROM document_version WHERE id = $1`, unsafe.ID).Scan(&ingest, &reason))
	assert.Equal(t, []string{"quarantined", documents.ArchiveUnsafePath}, []string{ingest, reason})
	assert.Empty(t, expanded(t, unsafe.ID), "nothing is extracted from a refused archive")

	_, err = admin(t).Exec(ctx, `UPDATE document_version SET archive_expansion = 'pending', archive_claimed_until = NULL WHERE id = $1`, bundle.ID)
	require.NoError(t, err)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	var count int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM document_version WHERE archive_version_id = $1`, bundle.ID).Scan(&count))
	assert.Equal(t, 3, count, "a repeated expansion skips the entries already recorded")

	_, err = encrypt.RunOnce(ctx)
	require.NoError(t, err)
	received := 0
	for _, ev := range outboxTypes(t, tid.String()) {
		if ev == "TenderDocumentVersionReceived" {
			received++
		}
	}
	assert.Equal(t, 3, received, "each expanded file is encrypted and handed to ingestion; the archives are not")
}
