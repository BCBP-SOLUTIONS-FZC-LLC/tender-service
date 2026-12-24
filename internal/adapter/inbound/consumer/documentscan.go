package consumer

import (
	"context"

	"github.com/google/uuid"

	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

// ScanHandlers are the handlers of the documentscan queue (§6.2.2.16).
func ScanHandlers(s *svcdoc.ScanVerdicts) map[string][]Handler {
	return map[string][]Handler{"DocumentScanCompleted": {{
		Prepare: func(ctx context.Context, ev Event) (any, error) {
			in, err := Decode[svcdoc.ScanAnswer](ev)
			if err != nil {
				return nil, err
			}
			v, ok := in.Parse()
			if !ok || ev.TenantID == uuid.Nil {
				return nil, ErrPoison
			}
			return s.Prepare(ctx, ev.TenantID, v)
		},
		Apply: func(ctx context.Context, ev Event, prepared any) ([]string, error) {
			p, ok := prepared.(svcdoc.PreparedVerdict)
			if !ok {
				return nil, ErrPoison
			}
			return nil, s.Apply(ctx, ev.TenantID, p)
		},
	}}}
}
