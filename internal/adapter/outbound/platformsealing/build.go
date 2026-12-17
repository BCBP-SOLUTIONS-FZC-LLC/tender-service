package platformsealing

import (
	"context"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/augment"
	sealconfig "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/pades"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/transit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/tsa"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Set is the library's clients built once for a process, with the service's ports over them.
type Set struct {
	Keys    *Keys
	Stamps  *Stamps
	Records *Records
	PDFs    *PDFs

	transit *transit.Client
	tsa     *tsa.Client
}

// Build makes every client from the settings. A setting the library refuses fails here, at start-up, and never at the
// first seal. Settings.Warnings are the caller's to log.
func Build(s *sealconfig.Settings, log port.Logger) (*Set, error) {
	topts := []transit.Option{transit.WithLogger(log)}
	switch {
	case s.Pades.SigningBundle != nil:
		topts = append(topts, transit.WithSigningBundle(s.Pades.SigningBundle))
	case s.Pades.AllowNoSigningBundle:
		topts = append(topts, transit.WithoutSigningBundle())
	}
	keys, err := transit.New(s.Transit, topts...)
	if err != nil {
		return nil, fmt.Errorf("sealing key service: %w", err)
	}
	stamps, err := tsa.New(s.TSA, tsa.WithLogger(log))
	if err != nil {
		return nil, fmt.Errorf("timestamp service: %w", err)
	}
	records, err := seal.NewRecordSealer(keys, stamps, seal.WithLogger(log))
	if err != nil {
		return nil, fmt.Errorf("record sealer: %w", err)
	}
	augmenter, err := augment.New(s.Augment, augment.WithLogger(log))
	if err != nil {
		return nil, fmt.Errorf("augmenter: %w", err)
	}
	pdfs, err := pades.New(keys, keys, augmenter, s.Pades, append([]pades.Option{pades.WithLogger(log)}, s.PadesOptions...)...)
	if err != nil {
		return nil, fmt.Errorf("pdf sealer: %w", err)
	}
	return &Set{
		Keys: NewKeys(keys), Stamps: NewStamps(stamps), Records: NewRecords(records), PDFs: NewPDFs(pdfs),
		transit: keys, tsa: stamps,
	}, nil
}

// Probe checks that the timestamp service answers and, with a probe tenant, that its sealing key and chain are readable.
// A zero tenant leaves the key service out of the check.
func (s *Set) Probe(ctx context.Context, tenant uuid.UUID) error {
	targets := sealing.ProbeTargets{TSA: s.tsa}
	if tenant != uuid.Nil {
		targets.Transit, targets.ProbeTenant = s.transit, tenant
	}
	return sealing.Probe(ctx, targets)
}
