package consumer

import (
	"context"

	"github.com/google/uuid"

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
	indexed := apply(func(ctx context.Context, ev Event, in ingestEvent, prepared any) error {
		allowed, _ := prepared.(bool)
		return s.Indexed(ctx, ev.TenantID, in.DocumentVersionID, in.RoleVersion, allowed)
	})
	indexed.Prepare = func(ctx context.Context, ev Event) (any, error) { return s.AllowExtraction(ctx, ev.TenantID), nil }
	return map[string][]Handler{
		"DocumentReceived": {apply(func(ctx context.Context, ev Event, in ingestEvent, _ any) error {
			if in.CollectionID == nil {
				return nil
			}
			return s.Received(ctx, ev.TenantID, in.DocumentVersionID, *in.CollectionID)
		})},
		"DocumentClassificationProposed": {apply(func(ctx context.Context, ev Event, in ingestEvent, _ any) error {
			if in.DocumentRole == "" {
				return ErrPoison
			}
			return s.Proposed(ctx, ev.TenantID, in.DocumentVersionID, in.DocumentRole, in.RoleConfidence)
		})},
		"DocumentIndexed": {indexed},
		"DocumentQuarantined": {apply(func(ctx context.Context, ev Event, in ingestEvent, _ any) error {
			return s.Quarantined(ctx, ev.TenantID, in.DocumentVersionID, in.Reason, in.Stage, in.FailureCount)
		})},
		"DocumentPurged": {apply(func(ctx context.Context, ev Event, in ingestEvent, _ any) error {
			s.Purged(ctx, ev.TenantID, in.DocumentVersionID)
			return nil
		})},
		"DocumentSuperseded": {Acknowledge()},
	}
}
