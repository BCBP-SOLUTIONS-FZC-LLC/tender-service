package sealing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	// ResultConnectorSubmission is the result type of the idempotency row of a connector Submission record (§7.4.17 step 5).
	ResultConnectorSubmission = "connector_submission"
	// OpConnectorSubmission is the terminal-failure operation of a connector record that could not be written.
	OpConnectorSubmission = "connector_submission_record"
	// connectorAttempts is the bound of the decision step job on one record (§7.4.17 step 9).
	connectorAttempts = 24
	// pendingTable binds the encrypted record to the idempotency row kind.
	pendingTable = "idempotency_key"
	// connectorJob names the job in the identity of its transactions and in its evidence.
	connectorJob        = "decision_step"
	codeConnectorFailed = "CONNECTOR_RECORD_FAILED"
)

// connectorDue is the lease of a new row: already past, so the next run of the job claims it (§7.4.17 step 5).
var connectorDue = time.Unix(0, 0)

// ConnectorStep is a WorkflowTaskCompleted event that carries a connector type (§7.4.17 step 1). Outputs is the step's
// mapped outputs, which the engine leaves out of an event above 200 KB.
type ConnectorStep struct {
	TenantID      uuid.UUID
	TenderID      uuid.UUID
	StageID       uuid.UUID
	TaskID        uuid.UUID
	NodeKey       string
	ConnectorType string
	Outputs       json.RawMessage
	CompletedBy   *uuid.UUID
	At            time.Time
}

// PreparedConnector is what the handler reads and encrypts before the inbox transaction: the Domain Profile's mapping and
// the key service's ciphertext. Nil means the node is unmapped and the event is ignored.
type PreparedConnector struct {
	refusal   *sealing.ConnectorRefusal
	protected string
}

// ConnectorPayload is the record's fields as the idempotency row holds them, encrypted (§7.4.17 step 5).
type ConnectorPayload struct {
	TenderID    uuid.UUID  `json:"tender_id"`
	StageID     uuid.UUID  `json:"stage_id"`
	TaskID      uuid.UUID  `json:"task_id"`
	NodeKey     string     `json:"node_key"`
	CompletedBy *uuid.UUID `json:"completed_by_user_id,omitempty"`
	sealing.ConnectorRecord
}

type ConnectorIntakeDeps struct {
	Idem     port.IdempotencyStore
	Profiles port.ProfileSource
	Crypto   port.Encrypter
	Failures portlc.FailureRecorder
}

// ConnectorIntake is the inbox handler's side of a connector Submission record (§6.2.4.7, §7.4.17 steps 1 to 5).
type ConnectorIntake struct {
	d   ConnectorIntakeDeps
	now func() time.Time
}

func NewConnectorIntake(d ConnectorIntakeDeps) *ConnectorIntake {
	return &ConnectorIntake{d: d, now: time.Now}
}

// Prepare resolves the node's Submission kind from the Domain Profile and encrypts the record's fields, before the
// inbox transaction. An unmapped node answers nil. An event that cannot make a record is prepared as a refusal.
func (c *ConnectorIntake) Prepare(ctx context.Context, st ConnectorStep) (*PreparedConnector, error) {
	prof, err := c.d.Profiles.Latest(ctx, st.TenantID)
	if err != nil {
		return nil, err
	}
	kind, ok := prof.SubmissionNode(st.NodeKey)
	if !ok {
		return nil, nil
	}
	rec, err := sealing.ConnectorRecordFromOutputs(st.ConnectorType, sealing.SubmissionKind(kind), st.Outputs, st.At)
	if refused := new(sealing.ConnectorRefusal); errors.As(err, &refused) {
		return &PreparedConnector{refusal: refused}, nil
	} else if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(ConnectorPayload{TenderID: st.TenderID, StageID: st.StageID, TaskID: st.TaskID, NodeKey: st.NodeKey,
		CompletedBy: st.CompletedBy, ConnectorRecord: rec})
	if err != nil {
		return nil, err
	}
	protected, err := c.d.Crypto.Encrypt(ctx, st.TenantID, pendingTable, st.TaskID, raw)
	if err != nil {
		return nil, err
	}
	return &PreparedConnector{protected: protected}, nil
}

// Apply runs in the inbox transaction. It inserts the idempotency row keyed by the task id, with the encrypted fields,
// and calls no peer. A repeat finds the row and changes nothing. A step that cannot make a record writes the
// terminal-failure record, and its row is completed so a repeat writes no second record (§7.4.17 steps 4 and 5).
func (c *ConnectorIntake) Apply(ctx context.Context, st ConnectorStep, p *PreparedConnector) error {
	if p == nil {
		return nil
	}
	key := st.TaskID.String()
	fingerprint := idempotency.Fingerprint("EVENT", "WorkflowTaskCompleted", key, nil)
	due := connectorDue
	existing, err := c.d.Idem.Claim(ctx, st.TenantID, key, fingerprint, &due)
	if err != nil || existing != nil {
		return err
	}
	if p.refusal != nil {
		return c.refuse(ctx, st, key, p.refusal)
	}
	if err := c.d.Idem.SetPending(ctx, st.TenantID, key, ResultConnectorSubmission, st.TenderID); err != nil {
		return err
	}
	return c.d.Idem.SetPendingRequest(ctx, st.TenantID, key, p.protected)
}

func (c *ConnectorIntake) refuse(ctx context.Context, st ConnectorStep, key string, r *sealing.ConnectorRefusal) error {
	inputs := map[string]any{"task_id": st.TaskID, "node_key": st.NodeKey, "stage_id": st.StageID, "connector_type": st.ConnectorType, "reason": r.Reason}
	if err := c.d.Failures.Record(ctx, portlc.TerminalFailure{TenantID: st.TenantID, TenderID: &st.TenderID, Operation: OpConnectorSubmission,
		SubjectID: &st.TaskID, Inputs: inputs, Attempts: 1, ErrorCode: strings.ToUpper(r.Reason), At: c.now()}); err != nil {
		return err
	}
	return c.d.Idem.Complete(ctx, st.TenantID, key, idempotency.Result{Status: 422, Type: ResultConnectorSubmission})
}

type ConnectorRecordsDeps struct {
	Tx         port.Transactor
	Claims     port.ConnectorClaimer
	Idem       port.IdempotencyStore
	Crypto     port.Encrypter
	Principals portauth.Principals
	// Submissions holds the sealing, storing and announcing steps the manual route uses; its Sealer, KeyService, Sealed,
	// Store, Tenders, Evidence and Outbox are the job's.
	Submissions *Submissions
	Failures    portlc.FailureRecorder
	Lease       time.Duration
}

// ConnectorRecords is the decision step job's side of a connector Submission record (§7.4.17 steps 6 to 9).
type ConnectorRecords struct {
	d   ConnectorRecordsDeps
	now func() time.Time
}

func NewConnectorRecords(d ConnectorRecordsDeps) *ConnectorRecords {
	return &ConnectorRecords{d: d, now: time.Now}
}

// Pass claims the rows whose lease passed and seals each record. One row's failure does not stop the others. It answers
// the records written.
func (c *ConnectorRecords) Pass(ctx context.Context, batch int, lease time.Duration) (int, error) {
	rows, err := c.d.Claims.ClaimConnector(ctx, lease, batch)
	if err != nil {
		return 0, err
	}
	done := 0
	var failed error
	for _, row := range rows {
		ok, err := c.record(ctx, row)
		if ok {
			done++
		}
		failed = errors.Join(failed, err)
	}
	return done, failed
}

// record writes one row's record. A failure leaves the row for the next run, and at the last attempt writes the
// terminal-failure record and completes the row, which ends the claims (§7.4.17 step 9).
func (c *ConnectorRecords) record(ctx context.Context, row port.ConnectorRow) (bool, error) {
	var tenderID *uuid.UUID
	written, err := c.write(ctx, row, &tenderID)
	if err == nil {
		return written, nil
	}
	if row.Attempts < connectorAttempts {
		return false, fmt.Errorf("connector record %s: %w", row.Key, err)
	}
	return false, errors.Join(fmt.Errorf("connector record %s: %w", row.Key, err), c.giveUp(ctx, row, tenderID, err))
}

// write is one attempt: decrypt the fields, seal and store the record outside any transaction, then write it. It answers
// false when the row is gone or already completed.
func (c *ConnectorRecords) write(ctx context.Context, row port.ConnectorRow, tenderID **uuid.UUID) (bool, error) {
	taskID, err := uuid.Parse(row.Key)
	if err != nil {
		return false, err
	}
	var rec *idempotency.Record
	err = c.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		var e error
		rec, e = c.d.Idem.Lookup(ctx, row.TenantID, row.Key)
		return e
	})
	if err != nil || rec == nil || rec.Result != nil {
		return false, err
	}
	if rec.ActsOnID != uuid.Nil {
		tid := rec.ActsOnID
		*tenderID = &tid
	}
	plain, err := c.d.Crypto.Decrypt(ctx, row.TenantID, []port.Protected{{Table: pendingTable, RowID: taskID, Ciphertext: rec.Pending}})
	if err != nil {
		return false, err
	}
	var p ConnectorPayload
	if err := json.Unmarshal(plain[0], &p); err != nil {
		return false, err
	}
	principal, err := c.d.Principals.Principal(ctx, row.TenantID)
	if err != nil {
		return false, err
	}
	who := identity.Identity{TenantID: row.TenantID, UserID: principal.ID, RequestID: connectorJob}
	id := uuid.NewSHA1(row.TenantID, []byte("connector-submission:"+row.Key))
	objectKey := "tenants/" + row.TenantID.String() + "/submissions/" + id.String() + "/record.json"
	out, err := c.object(ctx, who, id, objectKey, p)
	if err != nil {
		return false, err
	}
	err = c.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		return c.effect(ctx, who, row.Key, id, objectKey, p, out)
	})
	return err == nil, err
}

// object stores the sealed record under a key derived from the task id. An object already stored there is the one a lost
// attempt left, and is reused (§7.4.17 step 7).
func (c *ConnectorRecords) object(ctx context.Context, who identity.Identity, id uuid.UUID, objectKey string, p ConnectorPayload) (stored, error) {
	s := c.d.Submissions
	if out, ok, err := s.reuse(ctx, objectKey); err != nil || ok {
		return out, err
	}
	record, err := s.connectorRecord(ctx, who, id, p)
	if err != nil {
		return stored{}, err
	}
	out, exists, err := s.putSealed(ctx, who.TenantID, id, p.TenderID, objectKey, record, p.SentAt.AddDate(s.d.LockYears, 0, 0))
	if err != nil || !exists {
		return out, err
	}
	out, _, err = s.reuse(ctx, objectKey)
	return out, err
}

// effect locks the Tender, inserts the record, appends SubmissionRecorded, enqueues TenderSubmissionIssued and completes
// the row (§7.4.17 step 8). The Tender may be in any state, because the issue happened (§6.2.4.7).
func (c *ConnectorRecords) effect(ctx context.Context, who identity.Identity, key string, id uuid.UUID, objectKey string, p ConnectorPayload, out stored) error {
	s := c.d.Submissions
	cur, err := s.d.Tenders.Lock(ctx, who.TenantID, p.TenderID)
	if err != nil {
		return err
	}
	rec := sealing.Submission{
		ID: id, TenantID: cur.TenantID, TenderID: cur.ID, Kind: p.Kind, Channel: p.Channel, SentAt: micro(p.SentAt), IssuedBy: who.UserID,
		IncludedArtifactIDs: []uuid.UUID{}, SealedObjectKey: objectKey, SealedHash: out.hash, SealKeyVersion: out.keyVersion,
		SealVersion: out.sealVersion, TSAProfile: out.tsaProfile, SealedAt: out.sealedAt, Source: sealing.SourceConnector,
	}
	if err := s.d.Store.InsertSubmission(ctx, rec); err != nil {
		return err
	}
	e, err := s.appendRecorded(ctx, who, rec)
	if err != nil {
		return err
	}
	if err := s.announce(ctx, who, cur, rec, e.Seq, nil); err != nil {
		return err
	}
	return c.d.Idem.Complete(ctx, who.TenantID, key, idempotency.Result{Status: 201, Type: ResultConnectorSubmission, ID: id})
}

// giveUp writes the terminal-failure record and completes the row, so the claim and the pruning job both let it go
// (§7.4.17 step 9).
func (c *ConnectorRecords) giveUp(ctx context.Context, row port.ConnectorRow, tenderID *uuid.UUID, cause error) error {
	taskID, err := uuid.Parse(row.Key)
	if err != nil {
		return err
	}
	code := codeConnectorFailed
	if e, ok := errcode.As(cause); ok {
		code = e.Code.Name()
	}
	return c.d.Tx.RunInTenantTx(ctx, row.TenantID, func(ctx context.Context) error {
		rec, err := c.d.Idem.Lookup(ctx, row.TenantID, row.Key)
		if err != nil || rec == nil || rec.Result != nil {
			return err
		}
		if err := c.d.Failures.Record(ctx, portlc.TerminalFailure{TenantID: row.TenantID, TenderID: tenderID, Operation: OpConnectorSubmission,
			SubjectID: &taskID, Inputs: map[string]any{"task_id": taskID}, Attempts: row.Attempts, ErrorCode: code, At: c.now()}); err != nil {
			return err
		}
		return c.d.Idem.Complete(ctx, row.TenantID, row.Key, idempotency.Result{Status: 500, Type: ResultConnectorSubmission})
	})
}

// connectorRecord builds the record the seal covers: the shape of §7.4.15 step 13 with the recipients and the named
// attachment hashes of the step in place of artifacts and documents.
func (s *Submissions) connectorRecord(ctx context.Context, who identity.Identity, id uuid.UUID, p ConnectorPayload) (map[string]any, error) {
	rec := map[string]any{
		"tenant_id": who.TenantID, "tender_id": p.TenderID, "submission_id": id, "kind": string(p.Kind), "channel": p.Channel,
		"sent_at": micro(p.SentAt).UTC(), "issuer_id": who.UserID, "source": sealing.SourceConnector, "task_id": p.TaskID,
		"node_key": p.NodeKey, "recipients": p.Recipients, "attachments": p.Attachments, "artifacts": []any{}, "external_inputs": []any{},
		"open_gaps": []any{}, "unresolved_register_items": []any{}, "invitations": []uuid.UUID{}, "register_items": []uuid.UUID{},
	}
	if p.MessageID != "" {
		rec["message_id"] = p.MessageID
	}
	if p.CompletedBy != nil {
		rec["completed_by_user_id"] = *p.CompletedBy
	}
	if s.d.Partners != nil {
		roles, err := s.d.Partners.PartnerRoles(ctx, who.TenantID, p.TenderID)
		if err != nil {
			return nil, err
		}
		partners := make([]map[string]any, len(roles))
		for i, r := range roles {
			partners[i] = map[string]any{"partner_id": r.ID, "role": r.Role}
		}
		rec["partners"] = partners
	}
	return rec, nil
}
