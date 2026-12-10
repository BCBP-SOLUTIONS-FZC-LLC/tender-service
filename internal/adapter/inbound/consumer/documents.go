package consumer

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

// ingestEvent is the part of an ingestion event the handlers read (§6.2.2.13).
type ingestEvent struct {
	DocumentVersionID uuid.UUID  `json:"document_version_id"`
	CollectionID      *uuid.UUID `json:"collection_id"`
	DocumentRole      string     `json:"document_role"`
	RoleConfidence    float64    `json:"role_confidence"`
	RoleVersion       int        `json:"role_version"`
	Reason            *string    `json:"reason"`
	Stage             *string    `json:"stage"`
	FailureCount      int        `json:"failure_count"`
}

// ingestPrepared is what an event's handler reads before its transaction: whether an extraction may be asked for, and the
// users a restricted Tender's notice names.
type ingestPrepared struct {
	allowExtraction bool
	audience        []uuid.UUID
	required        profile.RequiredDocumentsInput
}

func decodeIngest(ev Event) (ingestEvent, error) {
	in, err := Decode[ingestEvent](ev)
	if err == nil && in.DocumentVersionID == uuid.Nil {
		err = ErrPoison
	}
	return in, err
}

// IngestHandlers are the handlers of the llm_document queue (§6.2.2.13).
func IngestHandlers(s *svcdoc.IngestEvents) map[string][]Handler {
	apply := func(fn func(ctx context.Context, ev Event, in ingestEvent, prepared any) error) Handler {
		return Handler{Apply: func(ctx context.Context, ev Event, prepared any) ([]string, error) {
			in, err := decodeIngest(ev)
			if err != nil {
				return nil, err
			}
			return nil, fn(ctx, ev, in, prepared)
		}}
	}
	indexed := apply(func(ctx context.Context, ev Event, in ingestEvent, p any) error {
		pre, _ := p.(ingestPrepared)
		return s.Indexed(ctx, ev.TenantID, in.DocumentVersionID, in.RoleVersion, pre.allowExtraction, pre.audience)
	})
	indexed.Prepare = func(ctx context.Context, ev Event) (any, error) {
		in, err := decodeIngest(ev)
		if err != nil {
			return nil, err
		}
		audience, err := s.Audience(ctx, ev.TenantID, in.DocumentVersionID)
		return ingestPrepared{allowExtraction: s.AllowExtraction(ctx, ev.TenantID), audience: audience}, err
	}
	quarantined := apply(func(ctx context.Context, ev Event, in ingestEvent, p any) error {
		pre, _ := p.(ingestPrepared)
		return s.Quarantined(ctx, ev.TenantID, in.DocumentVersionID, in.Reason, in.Stage, in.FailureCount, pre.audience)
	})
	quarantined.Prepare = func(ctx context.Context, ev Event) (any, error) {
		in, err := decodeIngest(ev)
		if err != nil {
			return nil, err
		}
		audience, err := s.Audience(ctx, ev.TenantID, in.DocumentVersionID)
		return ingestPrepared{audience: audience}, err
	}
	proposed := apply(func(ctx context.Context, ev Event, in ingestEvent, p any) error {
		if in.DocumentRole == "" {
			return ErrPoison
		}
		pre, _ := p.(ingestPrepared)
		return s.Proposed(ctx, ev.TenantID, in.DocumentVersionID, in.DocumentRole, in.RoleConfidence, pre.required)
	})
	proposed.Prepare = func(ctx context.Context, ev Event) (any, error) {
		in, err := decodeIngest(ev)
		if err != nil || in.DocumentRole == "" {
			return nil, err
		}
		required, err := s.PrepareProposed(ctx, ev.TenantID, in.DocumentVersionID, in.DocumentRole)
		return ingestPrepared{required: required}, err
	}
	proposed.After = func(ctx context.Context, ev Event, _ any) error {
		in, err := decodeIngest(ev)
		if err != nil {
			return err
		}
		return s.AfterProposed(ctx, ev.TenantID, in.DocumentVersionID)
	}
	return map[string][]Handler{
		"DocumentReceived": {apply(func(ctx context.Context, ev Event, in ingestEvent, _ any) error {
			if in.CollectionID == nil {
				return nil
			}
			return s.Received(ctx, ev.TenantID, in.DocumentVersionID, *in.CollectionID)
		})},
		"DocumentClassificationProposed": {proposed},
		"DocumentIndexed":                {indexed},
		"DocumentQuarantined":            {quarantined},
		"DocumentPurged": {apply(func(ctx context.Context, ev Event, in ingestEvent, _ any) error {
			s.Purged(ctx, ev.TenantID, in.DocumentVersionID)
			return nil
		})},
		"DocumentSuperseded": {Acknowledge()},
	}
}

// completedEvent is the part of ExtractionCompleted the handler reads (§16.10).
type completedEvent struct {
	TenderID          *uuid.UUID      `json:"tender_id"`
	ArtefactID        string          `json:"artefact_id"`
	ArtefactVersionID string          `json:"artefact_version_id"`
	SchemaVersion     string          `json:"schema_version"`
	TriggerVersionID  *uuid.UUID      `json:"trigger_document_version_id"`
	Recipients        json.RawMessage `json:"recipients"`
}

// CompletionHandlers are the Documents handlers of the llm_generation queue (§6.2.2.14). The reads and the
// encryption run before the transaction; a result or profile version that cannot be read is dead-lettered.
func CompletionHandlers(s *svcdoc.Completions) map[string][]Handler {
	return map[string][]Handler{"ExtractionCompleted": {{
		Prepare: func(ctx context.Context, ev Event) (any, error) {
			in, err := Decode[completedEvent](ev)
			if err != nil {
				return nil, err
			}
			if in.ArtefactID == "" || in.ArtefactVersionID == "" || in.SchemaVersion == "" {
				return nil, ErrPoison
			}
			p, err := s.Prepare(ctx, ev.TenantID, svcdoc.Completed{
				TenderID: in.TenderID, ArtefactID: in.ArtefactID, ArtefactVersionID: in.ArtefactVersionID,
				SchemaVersion: in.SchemaVersion, TriggerVersionID: in.TriggerVersionID,
			})
			if errors.Is(err, svcdoc.ErrUnreadableResult) {
				return nil, errors.Join(ErrPoison, err)
			}
			return prepared{completion: p, recipients: in.Recipients}, err
		},
		Apply: func(ctx context.Context, _ Event, p any) ([]string, error) {
			pc, _ := p.(prepared)
			return nil, s.Apply(ctx, pc.completion, pc.recipients)
		},
		After: func(ctx context.Context, _ Event, p any) error {
			pc, _ := p.(prepared)
			s.AfterApply(ctx, pc.completion)
			return nil
		},
	}}}
}

type prepared struct {
	completion *svcdoc.PreparedCompletion
	recipients json.RawMessage
}
