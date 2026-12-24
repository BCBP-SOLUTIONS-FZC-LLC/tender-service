package documents

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const completionConsumer = "llm_generation"

// ErrUnreadableResult marks an extraction whose result or profile version cannot be decoded; it is dead-lettered.
var ErrUnreadableResult = errors.New("extraction result cannot be read")

// errVersionMoved aborts the transaction when another extraction recorded a version since the reads, so that
// redelivery repeats the handler (§7.2.14 step 6).
var errVersionMoved = errors.New("key information version changed since the read")

// Completed is the part of ExtractionCompleted the handler reads (§16.10).
type Completed struct {
	TenderID          *uuid.UUID
	ArtefactID        string
	ArtefactVersionID string
	SchemaVersion     string
	TriggerVersionID  *uuid.UUID
	Recipients        json.RawMessage
}

// PreparedCompletion holds what the reads before the transaction produced.
type PreparedCompletion struct {
	tenderID uuid.UUID
	previous *documents.KeyVersion
	version  documents.KeyVersion
	info     documents.KeyInformation
	dates    map[string]time.Time
	changed  int
	// dependent is true when Sections were written against the previous version (§7.2.13 step 1).
	dependent bool
	// gapOnMissing are the schema's fields whose missing evidence raises a gap (§7.2.14 step 10).
	gapOnMissing map[string]bool
	// gaps are the sealed gaps of the fields with no supporting evidence that the profile marks, and present the
	// fields that have an outcome.
	gaps    []profile.SealedKeyGap
	present []string
	// recorded is true when Apply inserted the version, so that the stage trigger check runs for it after the commit.
	recorded bool
}

// Completions records a finished extraction as the next Key Tender Information version (§7.2.14).
type Completions struct {
	tx       port.Transactor
	tenders  portlc.TenderAccess
	dates    portlc.KeyDates
	keys     portdoc.KeyStore
	reader   portdoc.ExtractionReader
	profiles port.ProfileSource
	crypto   port.Encrypter
	evidence port.EvidenceLog
	outbox   port.Outbox
	metrics  port.Metrics
	log      port.Logger
	now      func() time.Time
	// dependents is the Authoring module's key-field dependence; nil flags no key-field change.
	dependents portdoc.KeyDependents
	triggers   portlc.StageTriggers
}

// WithStageTriggers names the stage trigger check, run after a version is recorded (§7.1.34).
func (c *Completions) WithStageTriggers(t portlc.StageTriggers) *Completions {
	c.triggers = t
	return c
}

// WithDependents names the Authoring module that reports Sections written against a Key Tender Information version.
func (c *Completions) WithDependents(d portdoc.KeyDependents) *Completions {
	c.dependents = d
	return c
}

type CompletionDeps struct {
	Tx       port.Transactor
	Tenders  portlc.TenderAccess
	Dates    portlc.KeyDates
	Keys     portdoc.KeyStore
	Reader   portdoc.ExtractionReader
	Profiles port.ProfileSource
	Crypto   port.Encrypter
	Evidence port.EvidenceLog
	Outbox   port.Outbox
	Metrics  port.Metrics
	Log      port.Logger
}

func NewCompletions(d CompletionDeps) *Completions {
	return &Completions{tx: d.Tx, tenders: d.Tenders, dates: d.Dates, keys: d.Keys, reader: d.Reader, profiles: d.Profiles,
		crypto: d.Crypto, evidence: d.Evidence, outbox: d.Outbox, metrics: d.Metrics, log: d.Log, now: time.Now}
}

// Prepare makes the reads of steps 1 to 5 before the transaction. It returns nil for an event that names no
// Tender, which is acknowledged.
func (c *Completions) Prepare(ctx context.Context, tenantID uuid.UUID, e Completed) (*PreparedCompletion, error) {
	if e.TenderID == nil {
		c.metrics.InboundUnmatched("ExtractionCompleted")
		c.log.Warn("extraction completed for no Tender", map[string]any{"consumer": completionConsumer, "artefact_id": e.ArtefactID})
		return nil, nil
	}
	info, err := c.reader.ReadExtraction(ctx, tenantID, e.ArtefactID, e.ArtefactVersionID)
	if err != nil {
		return nil, err
	}
	prof, err := c.profiles.Pinned(ctx, tenantID, e.SchemaVersion)
	if err != nil {
		if ec, ok := errcode.As(err); ok && ec.Code == errcode.ProfileVersionNotFound {
			return nil, errors.Join(ErrUnreadableResult, err)
		}
		return nil, err
	}
	p := &PreparedCompletion{tenderID: *e.TenderID}
	var prev documents.KeyInformation
	err = c.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		latest, err := c.keys.LatestKey(ctx, tenantID, *e.TenderID)
		if errors.Is(err, documents.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p.previous = &latest
		return nil
	})
	if err != nil {
		return nil, err
	}
	if p.previous != nil {
		plain, err := c.crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: documents.KeyTable, RowID: p.previous.ID, Ciphertext: p.previous.Protected}})
		if err != nil {
			return nil, err
		}
		if prev, err = documents.ParseKeyInformation(plain[0]); err != nil {
			return nil, err
		}
	}
	groups := map[string]string{}
	p.gapOnMissing = map[string]bool{}
	if ref, ok := prof.ExtractionSchemaRef(); ok {
		if s, ok := prof.ExtractionSchema(ref); ok {
			for _, f := range s.Fields {
				groups[f.FieldKey] = f.Group
				p.gapOnMissing[f.FieldKey] = f.GapOnMissing
			}
		}
	}
	for i := range info.Fields {
		if g, ok := groups[info.Fields[i].Key]; ok {
			info.Fields[i].Group = g
		}
	}
	p.info = documents.CarryForward(prev, info)
	p.changed = len(documents.ChangedKeys(prev, p.info))
	if p.previous != nil && p.changed > 0 && c.dependents != nil {
		previousID := p.previous.ID
		if err := c.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
			var err error
			p.dependent, err = c.dependents.SectionsDependOn(ctx, tenantID, *e.TenderID, previousID)
			return err
		}); err != nil {
			return nil, err
		}
	}
	if c.dependents != nil {
		var missing []string
		for _, f := range p.info.Fields {
			switch {
			case f.Outcome != documents.OutcomeNoSupport:
				p.present = append(p.present, f.Key)
			case p.gapOnMissing[f.Key]:
				missing = append(missing, f.Key)
			}
		}
		if len(missing) > 0 {
			if p.gaps, err = c.dependents.SealKeyGaps(ctx, tenantID, missing); err != nil {
				return nil, err
			}
		}
	}
	p.dates = keyDates(p.info, prof.DateFields())
	ref := e.ArtefactVersionID
	p.version = documents.KeyVersion{
		ID: uuid.Must(uuid.NewV7()), TenantID: tenantID, TenderID: *e.TenderID, ExtractionRef: &ref,
		ProfileVersion: e.SchemaVersion, SourceDocumentVersionID: e.TriggerVersionID,
	}
	b, err := json.Marshal(p.info)
	if err != nil {
		return nil, err
	}
	if p.version.Protected, err = c.crypto.Encrypt(ctx, tenantID, documents.KeyTable, p.version.ID, b); err != nil {
		return nil, err
	}
	return p, nil
}

// keyDates reads the dates of the profile's date fields; a field whose interpretation is no date is left out.
func keyDates(info documents.KeyInformation, fields map[string]string) map[string]time.Time {
	out := map[string]time.Time{}
	order := []string{documents.DateSubmission, documents.DateClarification, documents.DateOfferValidity}
	for _, kind := range order {
		f, ok := info.Field(fields[kind])
		if !ok || f.Outcome != documents.OutcomeFound {
			continue
		}
		var submission *time.Time
		if s, ok := out[documents.DateSubmission]; ok {
			submission = &s
		}
		if at, err := documents.KeyDate(kind, f.Interpretation, submission); err == nil {
			out[kind] = at
		}
	}
	return out
}

// Apply runs steps 6 to 9 in the inbox transaction.
func (c *Completions) Apply(ctx context.Context, p *PreparedCompletion, recipients json.RawMessage) error {
	if p == nil {
		return nil
	}
	p.recorded = false
	t, err := c.tenders.Lock(ctx, p.version.TenantID, p.tenderID)
	if isNotFound(err) {
		c.metrics.InboundUnmatched("ExtractionCompleted")
		c.log.Warn("extraction completed for an unknown Tender", map[string]any{"tender_id": p.tenderID.String()})
		return nil
	}
	if err != nil {
		return err
	}
	latest, err := c.keys.LatestKey(ctx, t.TenantID, t.ID)
	switch {
	case errors.Is(err, documents.ErrNotFound):
		if p.previous != nil {
			return errVersionMoved
		}
	case err != nil:
		return err
	case p.previous == nil || latest.ID != p.previous.ID || latest.RecordVersion != p.previous.RecordVersion:
		return errVersionMoved
	}
	v, inserted, err := c.keys.InsertKey(ctx, p.version)
	if err != nil || !inserted {
		return err
	}
	p.recorded = true
	entry, err := c.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: t.TenantID, ChainKey: t.ID, OccurredAt: c.now(), EntryType: documents.EntryKeyExtracted,
		Actor: evidence.JobActor(completionConsumer), Payload: documents.ExtractedFacts(v, p.info),
	})
	if err != nil {
		return err
	}
	flag, err := c.dates.Extracted(ctx, t, p.dates, entry.Seq)
	if err != nil {
		return err
	}
	actor := evidence.JobActor(completionConsumer)
	if flag != nil {
		if err := flagVersion(ctx, c.keys, c.evidence, actor, "", t.TenantID, t.ID, *flag, c.now(), documents.ReasonDeadlineMoved); err != nil {
			return err
		}
	}
	terminal := t.TerminalAt != nil || t.State.Closed()
	if !terminal && c.dependents != nil {
		if err := c.dependents.KeyFieldsExtracted(ctx, t.TenantID, t.ID, p.gaps, p.present); err != nil {
			return err
		}
	}
	if !terminal && p.dependent && v.SourceDocumentVersionID != nil {
		if err := flagVersion(ctx, c.keys, c.evidence, actor, "", t.TenantID, t.ID, *v.SourceDocumentVersionID, c.now(),
			documents.ReasonKeyFieldChanged); err != nil {
			return err
		}
	}
	for outcome, n := range p.info.OutcomeCounts() {
		c.metrics.ExtractionOutcome(outcome, n)
	}
	return c.outbox.Enqueue(ctx, c.announcement(v, p, recipients))
}

// AfterApply runs the stage trigger check for the version Apply recorded, once its transaction has committed (§7.1.34).
func (c *Completions) AfterApply(ctx context.Context, p *PreparedCompletion) {
	if p == nil || !p.recorded || c.triggers == nil {
		return
	}
	var found []portlc.KeyFieldValue
	for _, f := range p.info.Fields {
		if f.Outcome == documents.OutcomeFound {
			found = append(found, portlc.KeyFieldValue{Key: f.Key, Value: f.Interpretation["value"]})
		}
	}
	c.triggers.KeyFields(ctx, p.version.TenantID, p.tenderID, p.version.ID, found)
}

func (c *Completions) announcement(v documents.KeyVersion, p *PreparedCompletion, recipients json.RawMessage) port.Event {
	counts := p.info.OutcomeCounts()
	if len(recipients) == 0 {
		recipients = json.RawMessage("[]")
	}
	payload := map[string]any{
		"tender_id": v.TenderID, "kti_version_no": v.VersionNo, "profile_version": v.ProfileVersion, "recipients": recipients,
	}
	if v.SourceDocumentVersionID != nil {
		payload["source_document_version_id"] = *v.SourceDocumentVersionID
	}
	eventType := documents.EventKeyInformationExtracted
	if v.VersionNo > 1 {
		eventType = documents.EventKeyInformationReExtracted
		payload["previous_version_no"] = v.VersionNo - 1
		payload["changed_field_count"] = p.changed
	} else {
		payload["found_count"] = counts[documents.OutcomeFound]
		payload["not_applicable_count"] = counts[documents.OutcomeNotApplicable]
		payload["no_supporting_evidence_count"] = counts[documents.OutcomeNoSupport]
	}
	return port.Event{Type: eventType, TenantID: v.TenantID, OrderingKey: v.TenderID, Subject: v.TenderID.String(), Payload: payload}
}

func isNotFound(err error) bool {
	e, ok := errcode.As(err)
	return ok && e.Code == errcode.TenderNotFound
}
