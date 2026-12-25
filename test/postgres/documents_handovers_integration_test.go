//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const mailIntakePrincipal = "cluster.local/ns/tender-app/sa/email-ingestion-service"

// mailContacts answers the sender match of Company Records. A set gate holds every call until both deliveries of a race
// have looked up their message and found none.
type mailContacts struct {
	clients map[string][]uuid.UUID
	gate    *sync.WaitGroup
}

func (m *mailContacts) MatchClients(_ context.Context, _ uuid.UUID, sender string) ([]uuid.UUID, error) {
	if m.gate != nil {
		m.gate.Done()
		m.gate.Wait()
	}
	return m.clients[sender], nil
}

// mailEnv is the mail handover routes over the real services, store and triggers.
type mailEnv struct {
	*addendaEnv
	api       *httpAPI
	handovers *svcdoc.Handovers
	contacts  *mailContacts
}

func newMailEnv(t *testing.T) *mailEnv {
	t.Helper()
	e := newAddendaEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	contacts := &mailContacts{clients: map[string][]uuid.UUID{}}
	handovers := svcdoc.NewHandovers(e.docs, store, pgdoc.NewStore(pool), svclc.NewGate(e.tenders), contacts, openCrypto{}).
		WithExpiry(pglc.NewStore(tenantPool(t, postgres.RoleLoop)), postgres.NewTransactor(pool))
	api := newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{
		Handovers: handovers, Callers: documentshttp.Callers{MailIntake: mailIntakePrincipal},
	}))
	return &mailEnv{addendaEnv: e, api: api, handovers: handovers, contacts: contacts}
}

func (m *mailEnv) intake(path string, body any) *apiResponse {
	h := userHeaders(identity.Identity{TenantID: m.id.TenantID, Roles: []string{identity.SystemUser}})
	h.Set("x-user-id", identity.SystemUser)
	h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+mailIntakePrincipal)
	return m.api.send(h, http.MethodPost, "/api/v1/internal/tenants/"+m.id.TenantID.String()+path, body)
}

// stage takes an upload slot of the intake, puts the bytes there and returns the attachment of a delivery.
func (m *mailEnv) stage(t *testing.T, name string, content []byte) map[string]any {
	t.Helper()
	u := upload(name, content)
	slot := m.intake("/document-upload-slots", map[string]any{"files": []any{map[string]any{
		"client_file_id": name, "name": name, "size_bytes": u.SizeBytes, "media_type": u.MediaType, "sha256": u.SHA256,
	}}}).ok(t, http.StatusOK).JSON(t)["slots"].([]any)[0].(map[string]any)
	id := uuid.MustParse(slot["upload_id"].(string))
	m.objects.put(documents.StagingKey(m.id.TenantID, id), content)
	return map[string]any{"upload_id": id, "name": name, "size_bytes": u.SizeBytes, "media_type": u.MediaType, "sha256": u.SHA256,
		"mail_path": []any{}}
}

func mail(ref, sender string, attachments []any, links []any) map[string]any {
	if attachments == nil {
		attachments = []any{}
	}
	if links == nil {
		links = []any{}
	}
	return map[string]any{
		"message_ref": ref, "received_at": "2026-05-01T09:00:00Z", "sender": sender, "sender_check": "passed",
		"subject": "New bridge enquiry", "message_text": "Please bid", "text_truncated": false, "unreadable": false,
		"mail_kind": "new_enquiry", "mail_kind_source": "rule", "attachments": attachments, "left_out": []any{},
		"left_out_more_count": 0, "links": links, "links_more_count": 0,
	}
}

var pendingLink = []any{map[string]any{"url": "https://files.example/a", "text": "files", "result": "needs_download", "reason": "folder"}}

func (m *mailEnv) deliver(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	return m.intake("/document-handovers", body).ok(t, http.StatusCreated).JSON(t)
}

func (m *mailEnv) scalar(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestMailOfAKnownContactIsFiledAsANewTender(t *testing.T) {
	m := newMailEnv(t)
	client := insertClient(t, m.id.TenantID, false)
	m.contacts.clients["buyer@client.example"] = []uuid.UUID{client}
	content := []byte("%PDF-1.7 drawings")
	body := mail("m-filed", "buyer@client.example", []any{m.stage(t, "drawings.pdf", content), m.stage(t, "copy.pdf", content)}, pendingLink)

	got := m.deliver(t, body)

	assert.Equal(t, "new_tender", got["state"])
	tender := uuid.MustParse(got["tender_id"].(string))
	assert.Equal(t, 2, m.scalar(t, `SELECT count(*) FROM document_version WHERE tender_id = $1 AND handover_id IS NOT NULL
		AND source = 'mail_attachment'`, tender))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE tender_id = $1 AND duplicate_of_id IS NOT NULL`, tender))
	types := entryTypes(t, tender)
	assert.Equal(t, 1, count(types, "HandoverReceived"))
	assert.Equal(t, 1, count(types, "DocumentVersionReceived"))
	assert.Equal(t, 1, count(types, "DuplicateArrivalRecorded"))
	events := outboxTypes(t, tender.String())
	assert.Contains(t, events, "TenderReceived")
	assert.Contains(t, events, "TenderMailLinksPending")

	again := m.intake("/document-handovers", body).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, got["handover_id"], again["handover_id"])
	assert.Equal(t, true, again["duplicate"])
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM tender WHERE tenant_id = $1 AND client_id = $2`, m.id.TenantID, client))
}

func TestHeldMailIsReadAndAttachedToATender(t *testing.T) {
	m := newMailEnv(t)
	got := m.deliver(t, mail("m-held", "stranger@example.com", []any{m.stage(t, "boq.pdf", []byte("%PDF-1.7 boq"))}, nil))
	require.Equal(t, "held", got["state"])
	id := got["handover_id"].(string)

	items := m.api.do(m.id, http.MethodGet, "/api/v1/handovers", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, items, 1)
	assert.Equal(t, []any{"sender_not_known"}, items[0]["hold_reasons"])
	detail := m.api.do(m.id, http.MethodGet, "/api/v1/handovers/"+id, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Please bid", detail["message_text"])
	require.Len(t, detail["attachments"], 1)

	decided := m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match",
		map[string]any{"decision": "attach", "tender_id": m.tender}).ok(t, http.StatusOK).JSON(t)

	assert.EqualValues(t, 1, decided["versions_filed"])
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE tender_id = $1 AND handover_id = $2`, m.tender, id))
	assert.Equal(t, 1, count(entryTypes(t, m.tender), "HandoverDecided"))
	m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match", map[string]any{"decision": "reject"}).
		refused(t, http.StatusConflict, "HANDOVER_NOT_HELD")
	assert.Empty(t, m.api.do(m.id, http.MethodGet, "/api/v1/handovers", nil).ok(t, http.StatusOK).Items(t))
}

func TestHeldMailBecomesANewTender(t *testing.T) {
	m := newMailEnv(t)
	got := m.deliver(t, mail("m-new", "stranger@example.com", []any{m.stage(t, "boq.pdf", []byte("%PDF-1.7 boq"))}, nil))
	id := got["handover_id"].(string)

	decided := m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match",
		map[string]any{"decision": "new_tender", "title": "Harbour works"}).ok(t, http.StatusOK).JSON(t)

	tender := uuid.MustParse(decided["tender_id"].(string))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM tender WHERE id = $1 AND title = 'Harbour works'`, tender))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, tender))
}

func TestHeldMailThatExpiresIsReopened(t *testing.T) {
	m := newMailEnv(t)
	got := m.deliver(t, mail("m-expire", "stranger@example.com", []any{m.stage(t, "boq.pdf", []byte("%PDF-1.7 boq"))}, pendingLink))
	id := uuid.MustParse(got["handover_id"].(string))
	_, err := admin(t).Exec(context.Background(), `UPDATE handover SET hold_expires_at = now() - interval '1 minute' WHERE id = $1`, id)
	require.NoError(t, err)

	_, err = m.handovers.ExpireDue(context.Background())
	require.NoError(t, err)

	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM handover WHERE id = $1 AND state = 'rejected' AND rejection_reason = 'expired'`, id))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE handover_id = $1 AND deleted_at IS NOT NULL`, id))
	expired := m.api.do(m.id, http.MethodGet, "/api/v1/handovers?status=expired", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, expired, 1)

	reopen := func() map[string]any {
		return m.api.do(m.id, http.MethodPost, "/api/v1/handovers/"+id.String()+"/reopen", nil, "Idempotency-Key", "reopen-"+id.String()).
			ok(t, http.StatusOK).JSON(t)
	}
	reopened := reopen()

	assert.EqualValues(t, 1, reopened["versions_restored"])
	// A file added since does not change what the repeated reopening answers.
	file := m.stageLinkFile(t, id.String(), "later.pdf", []byte("%PDF-1.7 later"))
	m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id.String()+"/links/1/files", map[string]any{"items": []any{file}}).
		ok(t, http.StatusCreated)
	assert.EqualValues(t, 1, reopen()["versions_restored"])
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM handover WHERE id = $1 AND state = 'held' AND hold_expires_at > now()`, id))
	assert.Equal(t, 2, m.scalar(t, `SELECT count(*) FROM document_version WHERE handover_id = $1 AND deleted_at IS NULL`, id))
}

func TestMailLinkIsResolvedByUploadOrMarkedNotNeeded(t *testing.T) {
	m := newMailEnv(t)
	links := []any{pendingLink[0], map[string]any{"url": "https://files.example/b", "text": "more", "result": "needs_download", "reason": "no_access"}}
	id := m.deliver(t, mail("m-links", "stranger@example.com", nil, links))["handover_id"].(string)
	base := "/api/v1/handovers/" + id + "/links/"
	content := []byte("%PDF-1.7 downloaded")
	file := map[string]any{"name": "downloaded.pdf", "size_bytes": len(content), "media_type": "application/pdf", "sha256": upload("downloaded.pdf", content).SHA256}
	asked := map[string]any{"client_file_id": "1"}
	for k, v := range file {
		asked[k] = v
	}

	slot := m.api.do(m.id, http.MethodPost, base+"1/upload-urls", map[string]any{"files": []any{asked}}).ok(t, http.StatusOK).
		JSON(t)["slots"].([]any)[0].(map[string]any)
	uploadID := uuid.MustParse(slot["upload_id"].(string))
	m.objects.put(documents.StagingKey(m.id.TenantID, uploadID), content)
	file["upload_id"] = uploadID
	recorded := m.api.keyed(m.id, http.MethodPost, base+"1/files", map[string]any{"items": []any{file}}).ok(t, http.StatusCreated).JSON(t)

	assert.Equal(t, "uploaded", recorded["link"].(map[string]any)["state"])
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE handover_id = $1 AND source = 'mail_link'
		AND mail_link_no = 1 AND uploaded_by_subject_id = $2 AND tender_id IS NULL`, id, m.id.UserID))
	uploaded, err := pglc.NewStore(tenantPool(t, postgres.RoleApp)).UploadedVersions(m.ctx, m.id.TenantID, m.id.UserID, time.Time{}, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, uploaded, 1, "the export finds a file of a held handover")
	assert.False(t, uploaded[0].Recorded)

	marked := m.api.do(m.id, http.MethodPut, base+"2/state", map[string]any{"state": "not_needed"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "not_needed", marked["state"])
	m.api.do(m.id, http.MethodPut, base+"3/state", map[string]any{"state": "not_needed"}).refused(t, http.StatusNotFound, "HANDOVER_LINK_NOT_FOUND")

	decide := func() map[string]any {
		return m.api.do(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match",
			map[string]any{"decision": "attach", "tender_id": m.tender}, "Idempotency-Key", "attach-"+id).ok(t, http.StatusOK).JSON(t)
	}
	assert.EqualValues(t, 1, decide()["versions_filed"], "the file a person uploaded is filed with the mail")
	assert.EqualValues(t, 1, decide()["versions_filed"], "a repeat answers the same")
}

func TestTwoDeliveriesOfOneMailAtOnceMakeOneHandover(t *testing.T) {
	m := newMailEnv(t)
	m.contacts.gate = &sync.WaitGroup{}
	m.contacts.gate.Add(2)
	body := mail("m-race", "stranger@example.com", []any{m.stage(t, "boq.pdf", []byte("%PDF-1.7 boq"))}, pendingLink)

	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() { answers[i] = m.intake("/document-handovers", body) })
	}
	wg.Wait()

	assert.ElementsMatch(t, []int{http.StatusCreated, http.StatusOK}, []int{answers[0].Status, answers[1].Status},
		"%s %s", answers[0].Body, answers[1].Body)
	assert.Equal(t, answers[0].JSON(t)["handover_id"], answers[1].JSON(t)["handover_id"])
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM handover WHERE tenant_id = $1`, m.id.TenantID))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE tenant_id = $1 AND handover_id IS NOT NULL`, m.id.TenantID))
	assert.Equal(t, 1, count(outboxTypes(t, answers[0].JSON(t)["handover_id"].(string)), "TenderMailLinksPending"))
}

// handoverLockHook runs once, just before the first lock of a handover.
type handoverLockHook struct {
	portlc.HandoverStore
	hook func()
}

func (b *handoverLockHook) LockHandover(ctx context.Context, tenantID, handoverID uuid.UUID) (lifecycle.Handover, error) {
	if hook := b.hook; hook != nil {
		b.hook = nil
		hook()
	}
	return b.HandoverStore.LockHandover(ctx, tenantID, handoverID)
}

// stageLinkFile takes a link's upload slot, puts the bytes there and returns the item of a recording.
func (m *mailEnv) stageLinkFile(t *testing.T, handover, name string, content []byte) map[string]any {
	t.Helper()
	u := upload(name, content)
	file := map[string]any{"name": name, "size_bytes": u.SizeBytes, "media_type": u.MediaType, "sha256": u.SHA256}
	asked := map[string]any{"client_file_id": name}
	for k, v := range file {
		asked[k] = v
	}
	slot := m.api.do(m.id, http.MethodPost, "/api/v1/handovers/"+handover+"/links/1/upload-urls", map[string]any{"files": []any{asked}}).
		ok(t, http.StatusOK).JSON(t)["slots"].([]any)[0].(map[string]any)
	id := uuid.MustParse(slot["upload_id"].(string))
	m.objects.put(documents.StagingKey(m.id.TenantID, id), content)
	file["upload_id"] = id
	return file
}

// §7.2.23 step 6: a mail filed while its files are recorded has the recording run again, so the files enter the Tender.
func TestLinkFilesOfAMailFiledMeanwhileEnterTheTender(t *testing.T) {
	m := newMailEnv(t)
	id := m.deliver(t, mail("m-refiled", "stranger@example.com", nil, pendingLink))["handover_id"].(string)
	file := m.stageLinkFile(t, id, "late.pdf", []byte("%PDF-1.7 late"))
	pool := tenantPool(t, postgres.RoleApp)
	store := &handoverLockHook{HandoverStore: pglc.NewStore(pool), hook: func() {
		m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match", map[string]any{"decision": "attach", "tender_id": m.tender}).
			ok(t, http.StatusOK)
	}}
	racing := newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{
		Handovers: svcdoc.NewHandovers(m.docs, store, pgdoc.NewStore(pool), svclc.NewGate(m.tenders), m.contacts, openCrypto{}),
	}))

	racing.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/links/1/files", map[string]any{"items": []any{file}}).ok(t, http.StatusCreated)

	require.Nil(t, store.hook, "the mail was filed before the recording locked it")
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM document_version WHERE handover_id = $1 AND tender_id = $2`, id, m.tender))
	assert.Zero(t, m.scalar(t, `SELECT count(*) FROM document_version WHERE handover_id = $1 AND tender_id IS NULL`, id))
}

// A repeated recording answers what it stored after the Tender closed, or after the mail was rejected, at view level.
func TestReplayedLinkRecordingAnswersAfterTheMailIsDecidedOrItsTenderCloses(t *testing.T) {
	for name, decide := range map[string]func(t *testing.T, m *mailEnv, id string){
		"rejected": func(t *testing.T, m *mailEnv, id string) {
			m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match", map[string]any{"decision": "reject"}).ok(t, http.StatusOK)
		},
		"its Tender closed": func(t *testing.T, m *mailEnv, id string) {
			m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match", map[string]any{"decision": "attach", "tender_id": m.tender}).
				ok(t, http.StatusOK)
			closeTender(t, m.tender)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMailEnv(t)
			id := m.deliver(t, mail("m-replay", "stranger@example.com", nil, pendingLink))["handover_id"].(string)
			body := map[string]any{"items": []any{m.stageLinkFile(t, id, "a.pdf", []byte("%PDF-1.7 a"))}}
			record := func() *apiResponse {
				return m.api.do(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/links/1/files", body, "Idempotency-Key", "rec-"+id)
			}
			first := record().ok(t, http.StatusCreated).JSON(t)
			decide(t, m, id)

			again := record().ok(t, http.StatusCreated).JSON(t)

			assert.Equal(t, first["versions"].([]any)[0].(map[string]any)["version_id"], again["versions"].([]any)[0].(map[string]any)["version_id"])
		})
	}
}

// The thread of a filed mail suggests its Tender before the reference does (LLD §7.1.15 step 9).
func TestReplyToAFiledMailIsHeldForItsTender(t *testing.T) {
	m := newMailEnv(t)
	m.contacts.clients["buyer@client.example"] = []uuid.UUID{insertClient(t, m.id.TenantID, false)}
	first := mail("m-first", "buyer@client.example", nil, pendingLink)
	first["internet_message_id"] = "<first@client.example>"
	filed := m.deliver(t, first)
	reply := mail("m-reply", "buyer@client.example", nil, nil)
	reply["thread_refs"] = []any{"<first@client.example>"}

	held := m.deliver(t, reply)

	assert.Equal(t, "held", held["state"])
	assert.Equal(t, filed["tender_id"], held["matched_tender_id"])
	page := m.api.do(m.id, http.MethodGet, "/api/v1/handovers?limit=1", nil).ok(t, http.StatusOK)
	assert.Equal(t, []any{"matches_tender"}, page.Items(t)[0]["hold_reasons"])
	m.deliver(t, mail("m-second", "stranger@example.com", nil, nil))
	cursor := m.api.do(m.id, http.MethodGet, "/api/v1/handovers?limit=1", nil).ok(t, http.StatusOK).Next(t)
	require.NotEmpty(t, cursor)
	assert.Len(t, m.api.do(m.id, http.MethodGet, "/api/v1/handovers?limit=1&cursor="+cursor, nil).ok(t, http.StatusOK).Items(t), 1)

	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	links, err := store.TenderMailLinks(m.ctx, m.id.TenantID, uuid.MustParse(filed["tender_id"].(string)))
	require.NoError(t, err)
	assert.Len(t, links, 1)
	exists, err := store.HandoverExists(m.ctx, m.id.TenantID, uuid.MustParse(held["handover_id"].(string)))
	require.NoError(t, err)
	assert.True(t, exists)
}

// ageDecision dates a mail's decision back, past the freeze that keeps a decided handover unchanged.
func ageDecision(t *testing.T, handover uuid.UUID, days int) {
	t.Helper()
	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE handover SET decided_at = now() - make_interval(days => $2) WHERE id = $1`, handover, days)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

func readyToClear(t *testing.T, handover uuid.UUID) bool {
	t.Helper()
	purge := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	found := false
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RolePurge)).RunInTx(context.Background(), func(ctx context.Context) error {
		ready, err := purge.ReadyToClear(ctx, 1_000_000)
		for _, h := range ready {
			found = found || h.ID == handover
		}
		return err
	}))
	return found
}

// §7.2.9 step 7: the text stays while people work on the Tender or can reopen the mail, whether or not it ever had a file.
func TestMailTextStaysWhileItsTenderIsOpenOrItCanBeReopened(t *testing.T) {
	m := newMailEnv(t)
	decided := func(t *testing.T, messageID string, decision map[string]any) uuid.UUID {
		t.Helper()
		id := m.deliver(t, mail(messageID, "stranger@example.com", nil, nil))["handover_id"].(string)
		m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id+"/match", decision).ok(t, http.StatusOK)
		return uuid.MustParse(id)
	}
	rejected := decided(t, "m-rejected", map[string]any{"decision": "reject"})
	attached := decided(t, "m-attached", map[string]any{"decision": "attach", "tender_id": m.tender})

	assert.False(t, readyToClear(t, rejected), "a rejected mail keeps its text for the retention")
	ageDecision(t, rejected, 31)
	assert.True(t, readyToClear(t, rejected))

	ageDecision(t, attached, 31)
	assert.False(t, readyToClear(t, attached), "a filed mail keeps its text while its Tender is open")
	closeTender(t, m.tender)
	assert.True(t, readyToClear(t, attached))
}

// §7.2.9 step 7 and §19.4 step 5 run under the retention purge role; a decided handover accepts only those changes.
func TestDecidedMailAcceptsTheErasureOfItsSenderAndTheClearingOfItsText(t *testing.T) {
	m := newMailEnv(t)
	id := uuid.MustParse(m.deliver(t, mail("m-clear", "stranger@example.com", nil, nil))["handover_id"].(string))
	m.api.keyed(m.id, http.MethodPost, "/api/v1/handovers/"+id.String()+"/match", map[string]any{"decision": "reject"}).ok(t, http.StatusOK)
	ageDecision(t, id, 31)
	purge := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tx := postgres.NewTransactor(tenantPool(t, postgres.RolePurge))
	inTenant := func(fn func(ctx context.Context) error) error {
		return tx.RunInTenantTx(context.Background(), m.id.TenantID, fn)
	}

	require.NoError(t, inTenant(func(ctx context.Context) error { return purge.Protected(ctx, m.id.TenantID, id, "vault:v1:erased") }))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM handover WHERE id = $1 AND protected = 'vault:v1:erased'`, id))
	_, err := admin(t).Exec(context.Background(), `UPDATE handover SET sender_check = 'failed' WHERE id = $1`, id)
	require.ErrorContains(t, err, "a decided handover accepts no change")

	require.NoError(t, tx.RunInTx(context.Background(), func(ctx context.Context) error {
		ready, err := purge.ReadyToClear(ctx, 1_000_000)
		if err != nil {
			return err
		}
		for _, h := range ready {
			if h.ID == id {
				return purge.ClearText(ctx, id)
			}
		}
		t.Errorf("handover %s is not ready to clear", id)
		return nil
	}))
	require.NoError(t, inTenant(func(ctx context.Context) error { return purge.Protected(ctx, m.id.TenantID, id, "vault:v1:late") }))
	assert.Equal(t, 1, m.scalar(t, `SELECT count(*) FROM handover WHERE id = $1 AND protected IS NULL AND purged_at IS NOT NULL`, id),
		"a late erasure brings no text back")
}
